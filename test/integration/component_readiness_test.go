package integration

import (
	"context"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"cloud.google.com/go/civil"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	componentreadiness "github.com/openshift/sippy/pkg/api/componentreadiness"
	"github.com/openshift/sippy/pkg/api/componentreadiness/dataprovider/postgres"
	"github.com/openshift/sippy/pkg/api/componentreadiness/utils"
	crtype "github.com/openshift/sippy/pkg/apis/api/componentreport"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crview"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
	"github.com/openshift/sippy/pkg/db"
	"github.com/openshift/sippy/pkg/db/models"
	"github.com/openshift/sippy/pkg/util"
	intutil "github.com/openshift/sippy/test/integration/util"
)

// --- Seed data helpers ---

func crTestDB(t *testing.T) *db.DB {
	t.Helper()
	return intutil.NewTestDB(t, pgContainer)
}

// createVariantCombination, createProwJobWithVC, createTestOwnership, and
// createCumulativeSummary below are thin delegates to the shared intutil fixture helpers,
// kept as file-local wrappers (same names/signatures as before) so the ~250 call sites in
// this file didn't need to change. The actual row-creation logic lives once in
// test/integration/util/fixtures.go, shared with test/integration/tests_report_test.go.

func createVariantCombination(t *testing.T, dbc *db.DB, variants []string) models.VariantCombination {
	t.Helper()
	return intutil.CreateVariantCombination(t, dbc, variants)
}

func createProwJobWithVC(t *testing.T, dbc *db.DB, name, release string, vc models.VariantCombination) models.ProwJob {
	t.Helper()
	return intutil.CreateProwJobWithOptions(t, dbc, name, release, nil, intutil.WithVariantCombination(vc))
}

func createTestOwnership(t *testing.T, dbc *db.DB, testID uint, suiteID *uint, uniqueID, component string, caps []string) models.TestOwnership {
	t.Helper()
	return intutil.CreateTestOwnership(t, dbc, testID, suiteID, uniqueID, component,
		intutil.WithTestOwnershipJiraComponent(component), intutil.WithTestOwnershipCapabilities(caps))
}

type cumulativeSummaryOpts struct {
	prefixSumFailures    int64
	prefixMaxLastFailure *time.Time
	prefixMaxLastSuccess *time.Time
	lifecycle            string
}

type cumulativeSummaryOption func(*cumulativeSummaryOpts)

func withLastFailure(t time.Time) cumulativeSummaryOption {
	return func(o *cumulativeSummaryOpts) { o.prefixMaxLastFailure = &t }
}

func withLastSuccess(t time.Time) cumulativeSummaryOption {
	return func(o *cumulativeSummaryOpts) { o.prefixMaxLastSuccess = &t }
}

func withFailures(failures int64) cumulativeSummaryOption {
	return func(o *cumulativeSummaryOpts) { o.prefixSumFailures = failures }
}

func withLifecycle(lifecycle string) cumulativeSummaryOption {
	return func(o *cumulativeSummaryOpts) { o.lifecycle = lifecycle }
}

func createCumulativeSummary(t *testing.T, dbc *db.DB, date civil.Date, release string, testID, prowJobID, suiteID uint, runs, successes, flakes int64, options ...cumulativeSummaryOption) {
	t.Helper()
	var o cumulativeSummaryOpts
	for _, fn := range options {
		fn(&o)
	}
	intutilOpts := []intutil.CumulativeSummaryOption{intutil.WithCumulativeSummaryFailures(o.prefixSumFailures)}
	if o.lifecycle != "" {
		intutilOpts = append(intutilOpts, intutil.WithCumulativeSummaryLifecycle(o.lifecycle))
	}
	if o.prefixMaxLastFailure != nil {
		intutilOpts = append(intutilOpts, intutil.WithCumulativeSummaryLastFailure(*o.prefixMaxLastFailure))
	}
	if o.prefixMaxLastSuccess != nil {
		intutilOpts = append(intutilOpts, intutil.WithCumulativeSummaryLastSuccess(*o.prefixMaxLastSuccess))
	}
	intutil.CreateCumulativeSummary(t, dbc, date, release, testID, prowJobID, suiteID, runs, successes, flakes, intutilOpts...)
}

func createGARawData(t *testing.T, dbc *db.DB, release string, windowDays int, testID, prowJobID, suiteID uint, runs, passes, flakes int64) { //nolint:unparam
	t.Helper()
	ga := models.ProwGARawTestDatum{
		Release:    release,
		WindowDays: windowDays,
		TestID:     testID,
		ProwJobID:  prowJobID,
		SuiteID:    suiteID,
		Runs:       runs,
		Passes:     passes,
		Flakes:     flakes,
	}
	require.NoError(t, dbc.DB.Create(&ga).Error)
	require.NoError(t, dbc.DB.Exec("UPDATE release_definitions SET ga_data_loaded_date = ga_date WHERE release = ?", release).Error)
}

func createReleaseDefinition(t *testing.T, dbc *db.DB, release string, gaDate *civil.Date) {
	t.Helper()
	rd := models.ReleaseDefinition{
		Release: release,
		GADate:  gaDate,
	}
	require.NoError(t, dbc.DB.Create(&rd).Error)
}

func createProwJobRunForCR(t *testing.T, dbc *db.DB, prowJobID uint, release string, timestamp time.Time) models.ProwJobRun {
	t.Helper()
	run := models.ProwJobRun{
		ProwJobID:      prowJobID,
		ProwJobRelease: release,
		Timestamp:      timestamp,
		Succeeded:      true,
	}
	require.NoError(t, dbc.DB.Create(&run).Error)
	require.NoError(t, dbc.DB.Create(&models.ProwJobRunIDMap{
		ID:             run.ID,
		ProwJobRelease: run.ProwJobRelease,
		Timestamp:      run.Timestamp,
	}).Error, "creating ProwJobRunIDMap for Component Readiness run %d", run.ID)
	return run
}

func createProwJobRunTest(t *testing.T, dbc *db.DB, runID, prowJobID, testID uint, suiteID *uint, status int, release string, timestamp time.Time) {
	t.Helper()
	createProwJobRunTestWithLifecycle(t, dbc, runID, prowJobID, testID, suiteID, status, release, timestamp, "")
}

func createProwJobRunTestWithLifecycle(t *testing.T, dbc *db.DB, runID, prowJobID, testID uint, suiteID *uint, status int, release string, timestamp time.Time, lifecycle string) {
	t.Helper()
	pjrt := models.ProwJobRunTest{
		ProwJobRunID:        runID,
		ProwJobID:           prowJobID,
		ProwJobRunTimestamp: timestamp,
		ProwJobRunRelease:   release,
		TestID:              testID,
		SuiteID:             suiteID,
		Status:              status,
	}
	if lifecycle != "" {
		pjrt.Lifecycle = lifecycle
	}
	require.NoError(t, dbc.DB.Create(&pjrt).Error)
}

func setJobRunLabels(t *testing.T, dbc *db.DB, runID uint, labels []string) {
	t.Helper()
	require.NoError(t, dbc.DB.Model(&models.ProwJobRun{}).Where("id = ?", runID).
		Update("labels", pq.StringArray(labels)).Error)
}

func createTestOwnershipFull(t *testing.T, dbc *db.DB, testID uint, suiteID *uint, uniqueID, component string, caps []string, jiraComponentID *uint) models.TestOwnership {
	t.Helper()
	return intutil.CreateTestOwnership(t, dbc, testID, suiteID, uniqueID, component,
		intutil.WithTestOwnershipJiraComponent(component), intutil.WithTestOwnershipCapabilities(caps), intutil.WithTestOwnershipJiraComponentID(jiraComponentID))
}

func uintPtr(v uint) *uint { return &v }

func defaultReqOptions(release string) reqopts.RequestOptions {
	return reqopts.RequestOptions{
		ReleaseOptions: reqopts.ReleaseOptions{
			SampleRelease: reqopts.Release{
				Name:  release,
				Start: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
				End:   time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC),
			},
			BaseRelease: reqopts.Release{
				Name:  release,
				Start: time.Date(2024, 5, 15, 0, 0, 0, 0, time.UTC),
				End:   time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
			},
		},
		AnalysisOptions: reqopts.AnalysisOptions{VariantOption: reqopts.Variants{
			DBGroupBy:     sets.New[string]("Platform", "Network"),
			ColumnGroupBy: sets.New[string]("Platform"),
		}, AdvancedOption: reqopts.Advanced{
			MinimumFailure: 1,
		}},
	}
}

// crSeedData holds the shared seed data used by multiple tests.
type crSeedData struct {
	vcAWS   models.VariantCombination
	vcGCP   models.VariantCombination
	vcAWS2  models.VariantCombination // same DBGroupBy dims as vcAWS, different non-grouped dim
	jobAWS  models.ProwJob
	jobGCP  models.ProwJob
	jobAWS2 models.ProwJob
	test1   models.Test
	test2   models.Test
	test3   models.Test
	suite   models.Suite
	tow1    models.TestOwnership
	tow2    models.TestOwnership
	tow3    models.TestOwnership
}

// seedCRData creates a standard dataset for prefix-sum tests using release "4.16":
// - 3 variant combinations: aws+ovn, gcp+sdn, aws+sdn (same Platform=aws as vcAWS but different Network)
// - 3 prow jobs, one per VC
// - 3 tests across 2 components, with test ownerships
// - Cumulative summaries for a known date range
func seedCRData(t *testing.T, dbc *db.DB) crSeedData {
	t.Helper()
	release := "4.16"

	vcAWS := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	vcGCP := createVariantCombination(t, dbc, []string{"Platform:gcp", "Network:sdn"})
	vcAWS2 := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:sdn"})

	jobAWS := createProwJobWithVC(t, dbc, "periodic-e2e-aws-ovn", release, vcAWS)
	jobGCP := createProwJobWithVC(t, dbc, "periodic-e2e-gcp-sdn", release, vcGCP)
	jobAWS2 := createProwJobWithVC(t, dbc, "periodic-e2e-aws-sdn", release, vcAWS2)

	test1 := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] PVC should work")
	test2 := intutil.CreateTest(t, dbc, "openshift-tests:[sig-network] Services should serve")
	test3 := intutil.CreateTest(t, dbc, "openshift-tests:[sig-auth] RBAC should restrict")

	suite := intutil.CreateSuite(t, dbc, "openshift-tests")

	tow1 := createTestOwnership(t, dbc, test1.ID, &suite.ID, "openshift-tests:aaa", "Storage", []string{"PersistentVolumes", "IPv4"})
	tow2 := createTestOwnership(t, dbc, test2.ID, &suite.ID, "openshift-tests:bbb", "Networking", []string{"Services", "IPv4"})
	tow3 := createTestOwnership(t, dbc, test3.ID, &suite.ID, "openshift-tests:ccc", "Authentication", []string{"RBAC"})

	// Prefix sums: the query computes counts = end_date_value - start_date_value.
	// Date range [2024-06-01, 2024-06-15): lookupEnd = 2024-06-14, lookupStart = 2024-05-31.
	// We create rows at 2024-05-31 (start-1) and 2024-06-14 (end-1).
	startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
	endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

	// test1 on jobAWS: runs=10, successes=8, flakes=1 -> failures=1
	createCumulativeSummary(t, dbc, startMinus1, release, test1.ID, jobAWS.ID, suite.ID, 100, 90, 5)
	createCumulativeSummary(t, dbc, endMinus1, release, test1.ID, jobAWS.ID, suite.ID, 110, 98, 6)

	// test2 on jobGCP: runs=20, successes=15, flakes=2 -> failures=3
	createCumulativeSummary(t, dbc, startMinus1, release, test2.ID, jobGCP.ID, suite.ID, 50, 40, 3)
	createCumulativeSummary(t, dbc, endMinus1, release, test2.ID, jobGCP.ID, suite.ID, 70, 55, 5)

	// test1 on jobAWS2: runs=5, successes=4, flakes=0 -> failures=1
	createCumulativeSummary(t, dbc, startMinus1, release, test1.ID, jobAWS2.ID, suite.ID, 30, 25, 2)
	createCumulativeSummary(t, dbc, endMinus1, release, test1.ID, jobAWS2.ID, suite.ID, 35, 29, 2)

	// test3 on jobAWS: runs=8, successes=8, flakes=0 -> failures=0 (used for placeholder test)
	createCumulativeSummary(t, dbc, startMinus1, release, test3.ID, jobAWS.ID, suite.ID, 40, 40, 0)
	createCumulativeSummary(t, dbc, endMinus1, release, test3.ID, jobAWS.ID, suite.ID, 48, 48, 0)

	return crSeedData{
		vcAWS: vcAWS, vcGCP: vcGCP, vcAWS2: vcAWS2,
		jobAWS: jobAWS, jobGCP: jobGCP, jobAWS2: jobAWS2,
		test1: test1, test2: test2, test3: test3,
		suite: suite,
		tow1:  tow1, tow2: tow2, tow3: tow3,
	}
}

func TestQueryTestStatus_SampleResults(t *testing.T) {
	t.Run("sample offsets crossing UTC midnight select UTC dates", func(t *testing.T) {
		dbc := crTestDB(t)
		seed := seedCRData(t, dbc)
		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions("4.16")
		opts.SampleRelease.End = time.Date(2024, 6, 14, 0, 0, 0, 0, time.UTC)

		_, utcResult, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)
		key := crtest.KeyWithVariants{
			TestID:   seed.tow1.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		require.Equal(t, 10, utcResult[key.Encode()].TotalCount)

		offset := time.FixedZone("UTC-4", -4*60*60)
		opts.SampleRelease.Start = opts.SampleRelease.Start.In(offset)
		opts.SampleRelease.End = opts.SampleRelease.End.In(offset)
		_, offsetResult, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)
		assert.Equal(t, utcResult, offsetResult)
	})

	t.Run("basic aggregation", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"
		seed := seedCRData(t, dbc)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		includeVariants := map[string][]string{
			"Platform": {"aws", "gcp"},
			"Network":  {"ovn", "sdn"},
		}

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)
		require.NotEmpty(t, result)

		// test1 on jobAWS (Platform:aws, Network:ovn): runs=10, successes=8, flakes=1
		awsOvnKey := crtest.KeyWithVariants{
			TestID:   seed.tow1.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		ts, ok := result[awsOvnKey.Encode()]
		require.True(t, ok, "expected key %s in results", awsOvnKey.Encode())
		assert.Equal(t, 10, ts.TotalCount)
		assert.Equal(t, 8, ts.SuccessCount)
		assert.Equal(t, 1, ts.FlakeCount)
		assert.Equal(t, "Storage", ts.Component)

		// test2 on jobGCP (Platform:gcp, Network:sdn): runs=20, successes=15, flakes=2
		gcpSdnKey := crtest.KeyWithVariants{
			TestID:   seed.tow2.UniqueID,
			Variants: map[string]string{"Platform": "gcp", "Network": "sdn"},
		}
		ts2, ok := result[gcpSdnKey.Encode()]
		require.True(t, ok, "expected key %s in results", gcpSdnKey.Encode())
		assert.Equal(t, 20, ts2.TotalCount)
		assert.Equal(t, 15, ts2.SuccessCount)
		assert.Equal(t, 2, ts2.FlakeCount)
		assert.Equal(t, "Networking", ts2.Component)

		// test1 on jobAWS2 (Platform:aws, Network:sdn): runs=5, successes=4, flakes=0
		awsSdnKey := crtest.KeyWithVariants{
			TestID:   seed.tow1.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "sdn"},
		}
		ts3, ok := result[awsSdnKey.Encode()]
		require.True(t, ok, "expected key %s in results", awsSdnKey.Encode())
		assert.Equal(t, 5, ts3.TotalCount)
		assert.Equal(t, 4, ts3.SuccessCount)
		assert.Equal(t, 0, ts3.FlakeCount)
	})

	t.Run("variant filter", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"
		seedCRData(t, dbc)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		includeVariants := map[string][]string{
			"Platform": {"aws"},
		}

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		for _, ts := range result {
			if ts.Variants != nil {
				platform, ok := ts.Variants["Platform"]
				if ok {
					assert.Equal(t, "aws", platform, "only aws variants should be returned")
				}
			}
		}

		for key := range result {
			assert.NotContains(t, key, "gcp", "gcp variant should be filtered out")
		}
	})

	t.Run("variant grouping collapses same DBGroupBy dims", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		// Two VCs that share Platform:aws but differ on a non-grouped variant (Topology)
		vc1 := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:ha"})
		vc2 := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:single"})

		job1 := createProwJobWithVC(t, dbc, "periodic-e2e-aws-ha", release, vc1)
		job2 := createProwJobWithVC(t, dbc, "periodic-e2e-aws-single", release, vc2)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] PVC test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests")
		createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:pvc", "Storage", []string{"PVC"})

		startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
		endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

		// job1: runs=10, successes=8, flakes=1
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job1.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job1.ID, suite.ID, 110, 98, 6)

		// job2: runs=6, successes=5, flakes=0
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job2.ID, suite.ID, 50, 45, 2)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job2.ID, suite.ID, 56, 50, 2)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.VariantOption.DBGroupBy = sets.New[string]("Platform")

		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		// Both jobs collapse to the same group (Platform:aws), aggregating counts
		key := crtest.KeyWithVariants{
			TestID:   "openshift-tests:pvc",
			Variants: map[string]string{"Platform": "aws"},
		}
		ts, ok := result[key.Encode()]
		require.True(t, ok, "expected collapsed group key")
		assert.Equal(t, 16, ts.TotalCount, "runs should aggregate: 10 + 6")
		assert.Equal(t, 13, ts.SuccessCount, "successes should aggregate: 8 + 5")
		assert.Equal(t, 1, ts.FlakeCount, "flakes should aggregate: 1 + 0")
	})

	t.Run("minimum failure threshold", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"
		seed := seedCRData(t, dbc)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.AdvancedOption.MinimumFailure = 2
		includeVariants := map[string][]string{
			"Platform": {"aws", "gcp"},
			"Network":  {"ovn", "sdn"},
		}

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		// test2/jobGCP has 3 failures (>= 2), should appear via failure query
		gcpKey := crtest.KeyWithVariants{
			TestID:   seed.tow2.UniqueID,
			Variants: map[string]string{"Platform": "gcp", "Network": "sdn"},
		}
		ts, ok := result[gcpKey.Encode()]
		require.True(t, ok, "test2/gcp with 3 failures should pass MinimumFailure=2")
		assert.Equal(t, 20, ts.TotalCount)

		// test1/jobAWS has 1 failure (< 2) and no base-side data at all for this release, so it's a
		// one-sided test: belowThresholdRescueBranch surfaces it (PG/BQ parity fix) despite being
		// below MinimumFailure.
		awsOvnKey := crtest.KeyWithVariants{
			TestID:   seed.tow1.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		directTS, hasDirect := result[awsOvnKey.Encode()]
		require.True(t, hasDirect, "test1/aws-ovn with no base-side data should be rescued as a one-sided test")
		assert.Equal(t, 10, directTS.TotalCount)
	})

	t.Run("no data for release", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.99"

		// Create at least one VC so the query doesn't short-circuit on empty variantLookup
		vc := createVariantCombination(t, dbc, []string{"Platform:aws"})
		createProwJobWithVC(t, dbc, "periodic-e2e-aws-empty", release, vc)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)

		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)
		assert.Empty(t, result)
	})

	t.Run("RequestedVariants drill-down", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"
		seed := seedCRData(t, dbc)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}}
		includeVariants := map[string][]string{
			"Platform": {"aws", "gcp"},
			"Network":  {"ovn", "sdn"},
		}

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		// Only aws+ovn VC should match
		for _, ts := range result {
			if ts.Variants != nil {
				if p, ok := ts.Variants["Platform"]; ok {
					assert.Equal(t, "aws", p)
				}
				if n, ok := ts.Variants["Network"]; ok {
					assert.Equal(t, "ovn", n)
				}
			}
		}

		// test1 on aws+ovn should be present
		awsOvnKey := crtest.KeyWithVariants{
			TestID:   seed.tow1.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		_, ok := result[awsOvnKey.Encode()]
		assert.True(t, ok, "test1 on aws+ovn should be present with RequestedVariants drill-down")
	})

	t.Run("TestID drill-down", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"
		seed := seedCRData(t, dbc)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			TestID: seed.tow1.UniqueID, // "openshift-tests:aaa"
		}}
		includeVariants := map[string][]string{
			"Platform": {"aws", "gcp"},
			"Network":  {"ovn", "sdn"},
		}

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		// Only test1 entries should appear (excluding grid placeholders)
		for _, ts := range result {
			if isPlaceholderKey(ts.TestID) {
				continue
			}
			assert.Equal(t, seed.tow1.UniqueID, ts.TestID,
				"only test1 entries should appear with TestID drill-down")
		}
	})

	t.Run("Component drill-down", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"
		seed := seedCRData(t, dbc)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			Component: "Storage",
		}}
		includeVariants := map[string][]string{
			"Platform": {"aws", "gcp"},
			"Network":  {"ovn", "sdn"},
		}

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		// Query returns all tests (Storage and Networking).
		// Component filtering happens at the report generation level.
		// Verify Storage tests are present.
		storageFound := false
		for _, ts := range result {
			if ts.TestID == seed.tow1.UniqueID && ts.Component == "Storage" {
				storageFound = true
				break
			}
		}
		assert.True(t, storageFound, "Storage test should be in query results")
	})

	t.Run("Capability drill-down", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"
		seedCRData(t, dbc)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			Capability: "RBAC",
		}}
		includeVariants := map[string][]string{
			"Platform": {"aws", "gcp"},
			"Network":  {"ovn", "sdn"},
		}

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		// test3 has RBAC capability but 0 failures, so with MinimumFailure=1
		// it only appears as a placeholder. Check that no non-RBAC tests are returned.
		for _, ts := range result {
			if ts.TestID != "" && !isPlaceholderKey(ts.TestID) {
				assert.Contains(t, ts.Capabilities, "RBAC",
					"only tests with RBAC capability should appear")
			}
		}
	})

	t.Run("release isolation", func(t *testing.T) {
		dbc := crTestDB(t)
		sampleRelease := "4.17"
		distractorRelease := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		sampleJob := createProwJobWithVC(t, dbc, "periodic-e2e-aws-sample", sampleRelease, vc)
		distractorJob := createProwJobWithVC(t, dbc, "periodic-e2e-aws-distractor", distractorRelease, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] release isolation")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-ri")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:ri-test", "Storage", []string{"PVC"})

		startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
		endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

		// Sample release: runs=10, successes=8, flakes=1
		createCumulativeSummary(t, dbc, startMinus1, sampleRelease, test.ID, sampleJob.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, endMinus1, sampleRelease, test.ID, sampleJob.ID, suite.ID, 110, 98, 6)

		// Distractor release: much larger counts that would be obvious if leaked
		createCumulativeSummary(t, dbc, startMinus1, distractorRelease, test.ID, distractorJob.ID, suite.ID, 1000, 900, 50)
		createCumulativeSummary(t, dbc, endMinus1, distractorRelease, test.ID, distractorJob.ID, suite.ID, 2000, 1800, 100)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(sampleRelease)

		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		key := crtest.KeyWithVariants{
			TestID:   tow.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		ts, ok := result[key.Encode()]
		require.True(t, ok, "expected result for sample release")
		assert.Equal(t, 10, ts.TotalCount, "should only include data from the queried release, not the distractor")
	})

	t.Run("obsolete ownership excluded", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-obs", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] obsolete test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-obs")

		obsOwnership := models.TestOwnership{
			TestID:                test.ID,
			SuiteID:               &suite.ID,
			UniqueID:              "openshift-tests:obsolete",
			Name:                  "openshift-tests:obsolete",
			Component:             "Storage",
			Capabilities:          pq.StringArray{"PVC"},
			StaffApprovedObsolete: true,
		}
		require.NoError(t, dbc.DB.Create(&obsOwnership).Error)

		startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
		endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job.ID, suite.ID, 110, 98, 6)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)

		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		for _, ts := range result {
			assert.NotEqual(t, "openshift-tests:obsolete", ts.TestID,
				"obsolete test ownership should be excluded from results")
		}
	})

	t.Run("suite isolation", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-suite", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] multi-suite test")
		suiteA := intutil.CreateSuite(t, dbc, "suite-a")
		suiteB := intutil.CreateSuite(t, dbc, "suite-b")

		towA := createTestOwnership(t, dbc, test.ID, &suiteA.ID, "suite-a:multi", "Storage", []string{"PVC"})
		towB := createTestOwnership(t, dbc, test.ID, &suiteB.ID, "suite-b:multi", "Storage", []string{"PVC"})

		startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
		endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

		// suite-a: runs=10, successes=8, flakes=1
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job.ID, suiteA.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job.ID, suiteA.ID, 110, 98, 6)

		// suite-b: runs=20, successes=15, flakes=2
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job.ID, suiteB.ID, 50, 40, 3)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job.ID, suiteB.ID, 70, 55, 5)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)

		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		keyA := crtest.KeyWithVariants{
			TestID:   towA.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		keyB := crtest.KeyWithVariants{
			TestID:   towB.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}

		tsA, ok := result[keyA.Encode()]
		require.True(t, ok, "suite-a result should be present")
		assert.Equal(t, 10, tsA.TotalCount)
		assert.Equal(t, "suite-a", tsA.TestSuite)

		tsB, ok := result[keyB.Encode()]
		require.True(t, ok, "suite-b result should be present")
		assert.Equal(t, 20, tsB.TotalCount)
		assert.Equal(t, "suite-b", tsB.TestSuite)
	})

	t.Run("sample query uses compare-side variants in cross-compare view", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vcHA := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:ha"})
		vcSingle := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:single"})

		jobHA := createProwJobWithVC(t, dbc, "periodic-e2e-aws-ha", release, vcHA)
		jobSingle := createProwJobWithVC(t, dbc, "periodic-e2e-aws-single", release, vcSingle)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] cross-compare test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-cc")
		createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:cc-test", "Storage", []string{"PVC"})

		startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
		endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

		// HA: runs=10, successes=8, flakes=1
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, jobHA.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, jobHA.ID, suite.ID, 110, 98, 6)

		// Single: runs=20, successes=15, flakes=2
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, jobSingle.ID, suite.ID, 50, 40, 3)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, jobSingle.ID, suite.ID, 70, 55, 5)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.VariantOption.DBGroupBy = sets.New[string]("Platform", "Topology")
		opts.VariantOption.ColumnGroupBy = sets.New[string]("Platform")
		// Base-side: Topology:ha, but cross-compare swaps to Topology:single for sample
		opts.VariantOption.VariantCrossCompare = []string{"Topology"}
		opts.VariantOption.CompareVariants = map[string][]string{"Topology": {"single"}}

		// includeVariants has the base-side value
		includeVariants := map[string][]string{
			"Platform": {"aws"},
			"Topology": {"ha"},
		}

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		nonPlaceholders := filterPlaceholders(result)
		require.NotEmpty(t, nonPlaceholders, "should return results for cross-compare")
		for _, ts := range nonPlaceholders {
			assert.Equal(t, "single", ts.Variants["Topology"],
				"should return sample-side (single) data, not base-side (ha)")
			assert.Equal(t, 20, ts.TotalCount)
		}
	})

	t.Run("most recent failure date is included in results", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-lf", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] last failure test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-lf")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:lf-test", "Storage", []string{"PVC"})

		startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
		endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

		failTime := time.Date(2024, 6, 10, 18, 0, 0, 0, time.UTC)

		// runs=10, successes=8, flakes=1 -> failures=1
		// The end-of-window row carries the prefix_max_last_failure timestamp.
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job.ID, suite.ID, 110, 98, 6, withLastFailure(failTime))

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)

		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		key := crtest.KeyWithVariants{
			TestID:   tow.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		ts, ok := result[key.Encode()]
		require.True(t, ok, "expected result for test with failures")
		assert.False(t, ts.LastFailure.IsZero(), "LastFailure should be populated when prefix_max_last_failure is set")
		assert.Equal(t, failTime, ts.LastFailure,
			"LastFailure should match prefix_max_last_failure: got %v, want %v", ts.LastFailure, failTime)
	})

	t.Run("last failure picks MAX across multiple jobs in same variant group", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc1 := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:ha"})
		vc2 := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:single"})
		job1 := createProwJobWithVC(t, dbc, "periodic-e2e-aws-ha-lf", release, vc1)
		job2 := createProwJobWithVC(t, dbc, "periodic-e2e-aws-single-lf", release, vc2)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] multi-job last failure")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-mj-lf")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:mj-lf-test", "Storage", []string{"PVC"})

		startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
		endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

		earlierFailure := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
		laterFailure := time.Date(2024, 6, 12, 9, 0, 0, 0, time.UTC)

		// job1: runs=6, successes=4, flakes=1 -> failures=1, earlier failure timestamp
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job1.ID, suite.ID, 50, 45, 2)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job1.ID, suite.ID, 56, 49, 3, withLastFailure(earlierFailure))

		// job2: runs=8, successes=6, flakes=1 -> failures=1, later failure timestamp
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job2.ID, suite.ID, 30, 25, 1)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job2.ID, suite.ID, 38, 31, 2, withLastFailure(laterFailure))

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.VariantOption.DBGroupBy = sets.New[string]("Platform")

		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		key := crtest.KeyWithVariants{
			TestID:   tow.UniqueID,
			Variants: map[string]string{"Platform": "aws"},
		}
		ts, ok := result[key.Encode()]
		require.True(t, ok, "expected collapsed group result")
		assert.Equal(t, 14, ts.TotalCount, "runs should aggregate: 6 + 8")
		assert.Equal(t, laterFailure, ts.LastFailure,
			"LastFailure should be MAX across jobs: got %v, want %v", ts.LastFailure, laterFailure)
	})

	t.Run("last failure picks non-NULL when mixed with NULL across jobs", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc1 := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:ha"})
		vc2 := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:single"})
		job1 := createProwJobWithVC(t, dbc, "periodic-e2e-aws-ha-mixed", release, vc1)
		job2 := createProwJobWithVC(t, dbc, "periodic-e2e-aws-single-mixed", release, vc2)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] mixed null last failure")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-mix-lf")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:mix-lf-test", "Storage", []string{"PVC"})

		startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
		endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

		failTime := time.Date(2024, 6, 8, 15, 0, 0, 0, time.UTC)

		// job1: has a failure timestamp
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job1.ID, suite.ID, 50, 45, 2)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job1.ID, suite.ID, 56, 49, 3, withLastFailure(failTime))

		// job2: no failure timestamp (NULL prefix_max_last_failure)
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job2.ID, suite.ID, 30, 25, 1)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job2.ID, suite.ID, 38, 31, 2)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.VariantOption.DBGroupBy = sets.New[string]("Platform")

		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		key := crtest.KeyWithVariants{
			TestID:   tow.UniqueID,
			Variants: map[string]string{"Platform": "aws"},
		}
		ts, ok := result[key.Encode()]
		require.True(t, ok, "expected collapsed group result")
		assert.Equal(t, failTime, ts.LastFailure,
			"LastFailure should be the non-NULL value: got %v, want %v", ts.LastFailure, failTime)
	})

	t.Run("results limited to available data when requested range exceeds it", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-clamp", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] clamping test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-clamp")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:clamp-test", "Storage", []string{"PVC"})

		startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
		// Data only goes up to June 10, not June 14 (which the default range expects)
		clampedEnd := civil.Date{Year: 2024, Month: 6, Day: 10}

		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, clampedEnd, release, test.ID, job.ID, suite.ID, 107, 95, 6)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)

		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		key := crtest.KeyWithVariants{
			TestID:   tow.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		ts, ok := result[key.Encode()]
		require.True(t, ok, "expected result even with clamped date range")
		assert.Equal(t, 7, ts.TotalCount, "counts should reflect only the available data period")
	})

	t.Run("tests without a suite appear with empty suite name", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-nosuite", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] no suite test")
		tow := createTestOwnership(t, dbc, test.ID, nil, "openshift-tests:nosuite-test", "Storage", []string{"PVC"})

		startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
		endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job.ID, 0, 100, 90, 5)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job.ID, 0, 110, 98, 6)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)

		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		key := crtest.KeyWithVariants{
			TestID:   tow.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		ts, ok := result[key.Encode()]
		require.True(t, ok, "test with NULL suite_id should appear in results")
		assert.Equal(t, 10, ts.TotalCount)
		assert.Equal(t, "", ts.TestSuite, "suite name should be empty when test has no suite")
	})

	t.Run("test with no data before reporting period returns full period counts", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-coalesce", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] coalesce test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-co")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:coalesce-test", "Storage", []string{"PVC"})

		endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job.ID, suite.ID, 50, 40, 3)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)

		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		key := crtest.KeyWithVariants{
			TestID:   tow.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		ts, ok := result[key.Encode()]
		require.True(t, ok, "test should appear even with no prior data")
		assert.Equal(t, 50, ts.TotalCount)
		assert.Equal(t, 40, ts.SuccessCount)
		assert.Equal(t, 3, ts.FlakeCount)
	})

	t.Run("failure counts preserved when test also qualifies as placeholder", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-merge", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] merge test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-merge")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:merge-test", "Storage", []string{"PVC"})

		startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
		endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

		// runs=10, successes=7, flakes=1 -> failures=2
		createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job.ID, suite.ID, 110, 97, 6)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.AdvancedOption.MinimumFailure = 1

		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		key := crtest.KeyWithVariants{
			TestID:   tow.UniqueID,
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		ts, ok := result[key.Encode()]
		require.True(t, ok, "test should appear via failure query")
		assert.Equal(t, 10, ts.TotalCount, "failure counts should be preserved, not zeroed by placeholder")
		assert.Equal(t, 7, ts.SuccessCount)
		assert.Equal(t, 1, ts.FlakeCount)
	})

	t.Run("combined drill-down", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"
		seed := seedCRData(t, dbc)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			TestID:            seed.tow1.UniqueID,
			Capability:        "PersistentVolumes",
			RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}}
		includeVariants := map[string][]string{
			"Platform": {"aws", "gcp"},
			"Network":  {"ovn", "sdn"},
		}

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		// Should get exactly test1 on aws+ovn
		nonPlaceholder := filterPlaceholders(result)
		require.Len(t, nonPlaceholder, 1, "combined drill-down should yield exactly one non-placeholder result")

		ts := nonPlaceholder[0]
		assert.Equal(t, seed.tow1.UniqueID, ts.TestID)
		assert.Equal(t, "aws", ts.Variants["Platform"])
		assert.Equal(t, "ovn", ts.Variants["Network"])
		assert.Equal(t, 10, ts.TotalCount)
	})
}

func TestQueryTestStatus_SamplePullRequestAndPayloadFilters(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"
	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-cr-sample-filters", release, vc)
	differentReleaseJob := createProwJobWithVC(t, dbc, "periodic-cr-sample-filters-4.17", "4.17", vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] sample filter test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-sample-filters")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:sample-filters", "Storage", []string{"PVC"})

	pr123 := models.ProwPullRequest{Org: "openshift", Repo: "origin", Number: 123, SHA: "sample-filter-pr-123"}
	pr456 := models.ProwPullRequest{Org: "openshift", Repo: "origin", Number: 456, SHA: "sample-filter-pr-456"}
	pr123OtherRepoAndOrg := models.ProwPullRequest{Org: "kubernetes", Repo: "kubernetes", Number: 123, SHA: "sample-filter-pr-123-other-repo-org"}
	require.NoError(t, dbc.DB.Create(&pr123).Error)
	require.NoError(t, dbc.DB.Create(&pr456).Error)
	require.NoError(t, dbc.DB.Create(&pr123OtherRepoAndOrg).Error)

	payloadA := intutil.CreateReleaseTag(t, dbc, "4.16-payload-a", release, "nightly", "amd64", time.Date(2024, 6, 5, 0, 0, 0, 0, time.UTC))
	payloadB := intutil.CreateReleaseTag(t, dbc, "4.16-payload-b", release, "nightly", "amd64", time.Date(2024, 6, 8, 0, 0, 0, 0, time.UTC))
	payloadOther := intutil.CreateReleaseTag(t, dbc, "4.16-payload-other", release, "nightly", "amd64", time.Date(2024, 6, 10, 0, 0, 0, 0, time.UTC))

	type sampleRun struct {
		name       string
		at         time.Time
		pr         *models.ProwPullRequest
		tag        *models.ReleaseTag
		runRelease string
		status     int
	}
	fixtureRuns := []sampleRun{
		{name: "pr123-payload-a-fail", at: time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC), pr: &pr123, tag: &payloadA, status: 12},
		{name: "pr123-payload-a-pass", at: time.Date(2024, 6, 6, 12, 0, 0, 0, time.UTC), pr: &pr123, tag: &payloadA, status: 1},
		{name: "no-pr-payload-a-flake", at: time.Date(2024, 6, 7, 12, 0, 0, 0, time.UTC), tag: &payloadA, status: 13},
		{name: "no-pr-payload-b-pass", at: time.Date(2024, 6, 8, 12, 0, 0, 0, time.UTC), tag: &payloadB, status: 1},
		{name: "pr456-payload-a-fail", at: time.Date(2024, 6, 9, 12, 0, 0, 0, time.UTC), pr: &pr456, tag: &payloadA, status: 12},
		{name: "pr123-other-payload-pass", at: time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC), pr: &pr123, tag: &payloadOther, status: 1},
		// The payload is a 4.16 tag, but the Prow run is partitioned under 4.17.
		// Payload release pruning must use the authoritative Prow run release.
		{name: "pr123-payload-a-different-release-pass", at: time.Date(2024, 6, 11, 12, 0, 0, 0, time.UTC), pr: &pr123, tag: &payloadA, runRelease: "4.17", status: 1},
		{name: "same-pr-number-different-org-and-repo-fail", at: time.Date(2024, 6, 12, 12, 0, 0, 0, time.UTC), pr: &pr123OtherRepoAndOrg, tag: &payloadA, status: 12},
		{name: "pr123-payload-a-out-of-window", at: time.Date(2024, 5, 31, 12, 0, 0, 0, time.UTC), pr: &pr123, tag: &payloadA, status: 12},
	}
	runIDsByName := make(map[string]string, len(fixtureRuns))
	for _, fixture := range fixtureRuns {
		runRelease := fixture.runRelease
		if runRelease == "" {
			runRelease = release
		}
		fixtureJob := job
		if runRelease == differentReleaseJob.Release {
			fixtureJob = differentReleaseJob
		}
		run := createProwJobRunForCR(t, dbc, fixtureJob.ID, runRelease, fixture.at)
		runIDsByName[fixture.name] = strconv.FormatUint(uint64(run.ID), 10)
		createProwJobRunTest(t, dbc, run.ID, fixtureJob.ID, test.ID, &suite.ID, fixture.status, runRelease, fixture.at)
		if fixture.pr != nil {
			require.NoError(t, dbc.DB.Create(&models.ProwJobRunProwPullRequest{
				ProwJobRunID: run.ID, ProwPullRequestID: fixture.pr.ID,
				ProwJobRunRelease: runRelease, ProwJobRunTimestamp: fixture.at,
			}).Error, "linking %s to pull request", fixture.name)
		}
		if fixture.tag != nil {
			intutil.CreateReleaseJobRun(t, dbc, fixture.tag.ID, run.ID, fixtureJob.Name, "periodic", "success", "")
		}
		if fixture.name == "pr123-payload-a-different-release-pass" {
			// Exercise the fallback to prow_job_runs when the lookup map is stale.
			require.NoError(t, dbc.DB.Model(&models.ProwJobRunIDMap{}).
				Where("id = ?", run.ID).Update("prow_job_release", release).Error)
		}
	}

	provider := postgres.NewPostgresProvider(dbc, nil)
	baseOpts := defaultReqOptions(release)
	baseOpts.IncludeAllTests = true
	baseOpts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
	baseOpts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID}}

	filterCases := []struct {
		name          string
		pullRequest   *reqopts.PullRequest
		payload       *reqopts.Payload
		wantTotal     int
		wantSuccesses int
		wantFlakes    int
		wantRunNames  []string
	}{
		{
			name:          "pull request only excludes other PRs and out of window runs",
			pullRequest:   &reqopts.PullRequest{Org: "openshift", Repo: "origin", PRNumber: "123"},
			wantTotal:     4,
			wantSuccesses: 3,
			wantRunNames:  []string{"pr123-payload-a-fail", "pr123-payload-a-pass", "pr123-other-payload-pass", "pr123-payload-a-different-release-pass"},
		},
		{
			name:          "multiple payload tags include either tag and exclude out of window runs",
			payload:       &reqopts.Payload{Tags: []string{payloadA.ReleaseTag, payloadB.ReleaseTag}},
			wantTotal:     7,
			wantSuccesses: 3,
			wantFlakes:    1,
			wantRunNames:  []string{"pr123-payload-a-fail", "pr123-payload-a-pass", "no-pr-payload-a-flake", "no-pr-payload-b-pass", "pr456-payload-a-fail", "pr123-payload-a-different-release-pass", "same-pr-number-different-org-and-repo-fail"},
		},
		{
			name:          "pull request and payload are intersected",
			pullRequest:   &reqopts.PullRequest{Org: "openshift", Repo: "origin", PRNumber: "123"},
			payload:       &reqopts.Payload{Tags: []string{payloadA.ReleaseTag, payloadB.ReleaseTag}},
			wantTotal:     3,
			wantSuccesses: 2,
			wantRunNames:  []string{"pr123-payload-a-fail", "pr123-payload-a-pass", "pr123-payload-a-different-release-pass"},
		},
	}

	for _, tc := range filterCases {
		t.Run(tc.name, func(t *testing.T) {
			opts := baseOpts
			opts.SampleRelease.PullRequestOptions = tc.pullRequest
			opts.SampleRelease.PayloadOptions = tc.payload

			_, sample, errs := provider.QueryTestStatus(context.Background(), opts)
			require.Empty(t, errs)
			key := crtest.KeyWithVariants{TestID: tow.UniqueID, Variants: map[string]string{"Platform": "aws", "Network": "ovn"}}
			status, ok := sample[key.Encode()]
			require.True(t, ok, "expected filtered sample result for %s", key.Encode())
			assert.Equal(t, tc.wantTotal, status.TotalCount)
			assert.Equal(t, tc.wantSuccesses, status.SuccessCount)
			assert.Equal(t, tc.wantFlakes, status.FlakeCount)

			details, detailErrs := provider.QuerySampleJobRunTestStatus(context.Background(), opts,
				map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}},
				opts.SampleRelease.Start, opts.SampleRelease.End)
			require.Empty(t, detailErrs)
			var summaries []crstatus.TestDetailsSummary
			for _, jobSummaries := range details {
				summaries = append(summaries, jobSummaries...)
			}
			require.Len(t, summaries, 2, "the two release-specific ProwJobs produce separate job summaries")
			gotRunIDs := sets.New[string]()
			for _, summary := range summaries {
				for _, run := range summary.JobRuns {
					gotRunIDs.Insert(run.ProwJobRunID)
				}
			}
			assert.Len(t, gotRunIDs, tc.wantTotal)
			for _, name := range tc.wantRunNames {
				assert.True(t, gotRunIDs.Has(runIDsByName[name]), "expected sample details to include %s", name)
			}
		})
	}
}

func TestQueryBaseTestStatus_PrefixSum(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"
	seed := seedCRData(t, dbc)

	// Seed base period data: BaseRelease = [2024-05-15, 2024-06-01)
	// QueryBaseTestStatus constructs: baseRange = {Start:2024-05-15, End:2024-06-02}
	// lookupStart = Start.AddDays(-1) = 2024-05-14
	// lookupEnd = End.AddDays(-1) = 2024-06-01
	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}

	createCumulativeSummary(t, dbc, baseLookupStart, release, seed.test1.ID, seed.jobAWS.ID, seed.suite.ID, 80, 75, 3)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, seed.test1.ID, seed.jobAWS.ID, seed.suite.ID, 100, 90, 5)
	// base_runs = 100-80=20, base_successes = 90-75=15, base_flakes = 5-3=2

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	includeVariants := map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}
	opts.VariantOption.IncludeVariants = includeVariants

	result, errs := provider.QueryBaseTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	awsOvnKey := crtest.KeyWithVariants{
		TestID:   seed.tow1.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}
	ts, ok := result[awsOvnKey.Encode()]
	require.True(t, ok, "expected base test status for test1 on aws+ovn")
	assert.Equal(t, 20, ts.TotalCount)
	assert.Equal(t, 15, ts.SuccessCount)
	assert.Equal(t, 2, ts.FlakeCount)
}

// TestQueryBaseTestStatus_BelowMinimumFailure covers the standalone query path
// (queryTestStatusCTE, used only by release-fallback). Unlike the combined query, this path has
// no "other side" to cross-reference, so TRT-2883 is fixed by dropping the SQL-level
// MinimumFailure filter entirely rather than adding a cross-branch. This test confirms a base
// test with failures below MinimumFailure is still returned instead of being filtered out.
func TestQueryBaseTestStatus_BelowMinimumFailure(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"
	seed := seedCRData(t, dbc)

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}

	// base: 100 runs, 99 successes -> 1 failure, well below MinimumFailure=3
	createCumulativeSummary(t, dbc, baseLookupStart, release, seed.test1.ID, seed.jobAWS.ID, seed.suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, seed.test1.ID, seed.jobAWS.ID, seed.suite.ID, 100, 99, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.AdvancedOption.MinimumFailure = 3
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	result, errs := provider.QueryBaseTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	awsOvnKey := crtest.KeyWithVariants{
		TestID:   seed.tow1.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}
	ts, ok := result[awsOvnKey.Encode()]
	require.True(t, ok, "base test with 1 failure (< MinimumFailure=3) should still be returned")
	assert.Equal(t, 100, ts.TotalCount)
	assert.Equal(t, 99, ts.SuccessCount)
}

func TestQueryTestStatus_DifferentBaseAndSampleReleases(t *testing.T) {
	dbc := crTestDB(t)
	baseRelease := "4.16"
	sampleRelease := "4.17"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	baseJob := createProwJobWithVC(t, dbc, "periodic-e2e-aws-base", baseRelease, vc)
	sampleJob := createProwJobWithVC(t, dbc, "periodic-e2e-aws-sample", sampleRelease, vc)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] cross-release test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-xr")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:xr-test", "Storage", []string{"PVC"})

	// Base period: [2024-05-15, 2024-06-01) -> lookupStart=2024-05-14, lookupEnd=2024-06-01
	// runs=20, successes=15, flakes=2
	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	createCumulativeSummary(t, dbc, baseLookupStart, baseRelease, test.ID, baseJob.ID, suite.ID, 80, 75, 3)
	createCumulativeSummary(t, dbc, baseLookupEnd, baseRelease, test.ID, baseJob.ID, suite.ID, 100, 90, 5)

	// Sample period: [2024-06-01, 2024-06-15) -> lookupStart=2024-05-31, lookupEnd=2024-06-14
	// runs=10, successes=8, flakes=1
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}
	createCumulativeSummary(t, dbc, sampleLookupStart, sampleRelease, test.ID, sampleJob.ID, suite.ID, 100, 90, 5)
	createCumulativeSummary(t, dbc, sampleLookupEnd, sampleRelease, test.ID, sampleJob.ID, suite.ID, 110, 98, 6)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := reqopts.RequestOptions{
		ReleaseOptions: reqopts.ReleaseOptions{BaseRelease: reqopts.Release{
			Name:  baseRelease,
			Start: time.Date(2024, 5, 15, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
		}, SampleRelease: reqopts.Release{
			Name:  sampleRelease,
			Start: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC),
		}},
		AnalysisOptions: reqopts.AnalysisOptions{VariantOption: reqopts.Variants{
			DBGroupBy:       sets.New[string]("Platform", "Network"),
			ColumnGroupBy:   sets.New[string]("Platform"),
			IncludeVariants: map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}},
		}, AdvancedOption: reqopts.Advanced{
			MinimumFailure: 1,
		},
		},
	}

	key := crtest.KeyWithVariants{
		TestID:   tow.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}

	baseResult, errs := provider.QueryBaseTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	baseTS, ok := baseResult[key.Encode()]
	require.True(t, ok, "expected base result")
	assert.Equal(t, 20, baseTS.TotalCount, "base should reflect baseRelease data only")
	assert.Equal(t, 15, baseTS.SuccessCount)

	_, sampleResult, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	sampleTS, ok := sampleResult[key.Encode()]
	require.True(t, ok, "expected sample result")
	assert.Equal(t, 10, sampleTS.TotalCount, "sample should reflect sampleRelease data only")
	assert.Equal(t, 8, sampleTS.SuccessCount)
}

// TestQueryTestStatus_BelowThresholdBothSides confirms that when a test's failure count is
// below MinimumFailure on both the sample and base side, belowThresholdRescueBranchTemplate's
// LEFT JOIN finds a matching row on the other side but it's also below threshold (not NULL,
// not >= threshold), so neither side's rescue condition is met and the test is excluded from
// both result maps by default. With IncludeAllTests set (TRT-2923), the query instead uses the
// unconditional testBranchTemplate for both sides, so the same test is surfaced with its real
// counts — matching BigQuery, which has no SQL-level MinimumFailure gate at all.
func TestQueryTestStatus_BelowThresholdBothSides(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-both-below", release, vc)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-etcd] both below threshold test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-both-below")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:both-below", "Etcd", []string{"Quorum"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// base: 100 runs/99 success -> 1 failure < MinimumFailure=3
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 100, 99, 0)
	// sample: 100 runs/98 success -> 2 failures < MinimumFailure=3
	createCumulativeSummary(t, dbc, sampleLookupStart, release, test.ID, job.ID, suite.ID, 100, 99, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, test.ID, job.ID, suite.ID, 200, 197, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.AdvancedOption.MinimumFailure = 3
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	baseStatus, sampleStatus, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	key := crtest.KeyWithVariants{
		TestID:   tow.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}

	_, inSample := sampleStatus[key.Encode()]
	assert.False(t, inSample, "test below MinimumFailure on both sides should not appear in sample results")
	_, inBase := baseStatus[key.Encode()]
	assert.False(t, inBase, "test below MinimumFailure on both sides should not appear in base results")

	// Exact-test requests retain the optimized threshold branches unless the caller
	// explicitly requests all tests.
	opts.TestIDOptions = []reqopts.TestIdentification{{
		Component: "Etcd", Capability: "Quorum", TestID: tow.UniqueID,
	}}
	baseExact, sampleExact, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)
	_, inSampleExact := sampleExact[key.Encode()]
	assert.False(t, inSampleExact, "exact test below MinimumFailure on both sides should retain threshold filtering")
	_, inBaseExact := baseExact[key.Encode()]
	assert.False(t, inBaseExact, "exact test below MinimumFailure on both sides should retain threshold filtering")

	for _, scope := range []struct {
		name           string
		identification reqopts.TestIdentification
	}{
		{
			name:           "component only",
			identification: reqopts.TestIdentification{Component: "Etcd"},
		},
		{
			name:           "component and capability",
			identification: reqopts.TestIdentification{Component: "Etcd", Capability: "Quorum"},
		},
	} {
		t.Run(scope.name, func(t *testing.T) {
			scopedOpts := opts
			scopedOpts.TestIDOptions = []reqopts.TestIdentification{scope.identification}

			baseScoped, sampleScoped, scopedErrs := provider.QueryTestStatus(context.Background(), scopedOpts)
			require.Empty(t, scopedErrs)

			sampleTS, samplePresent := sampleScoped[key.Encode()]
			require.True(t, samplePresent, "scoped request should return the real sample row")
			assert.Equal(t, 100, sampleTS.TotalCount)
			assert.Equal(t, 98, sampleTS.SuccessCount)

			baseTS, basePresent := baseScoped[key.Encode()]
			require.True(t, basePresent, "scoped request should return the real base row")
			assert.Equal(t, 100, baseTS.TotalCount)
			assert.Equal(t, 99, baseTS.SuccessCount)

			generator := componentreadiness.NewComponentReportGenerator(provider, scopedOpts, dbc, nil, "")
			report, reportErrs := generator.GenerateReport(context.Background())
			require.Empty(t, reportErrs)
			row := findReportRow(t, report, "Etcd")
			column := findReportColumn(t, row, map[string]string{"Platform": "aws"})
			assert.Equal(t, crtest.NotSignificant, column.Status,
				"real rows below MinimumFailure on both sides should be assessed as NotSignificant")
		})
	}

	// With IncludeAllTests set, the same test should now be surfaced with its real counts.
	opts.TestIDOptions = nil
	opts.IncludeAllTests = true
	baseStatusAll, sampleStatusAll, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	sampleTS, inSampleAll := sampleStatusAll[key.Encode()]
	require.True(t, inSampleAll, "IncludeAllTests should surface a test below MinimumFailure on both sides in sample results")
	assert.Equal(t, 100, sampleTS.TotalCount)
	assert.Equal(t, 98, sampleTS.SuccessCount)

	baseTS, inBaseAll := baseStatusAll[key.Encode()]
	require.True(t, inBaseAll, "IncludeAllTests should surface a test below MinimumFailure on both sides in base results")
	assert.Equal(t, 100, baseTS.TotalCount)
	assert.Equal(t, 99, baseTS.SuccessCount)
}

// TestQueryTestStatus_OneSidedBelowThreshold confirms the PG/BigQuery parity fix: a test that
// only ran during one side's window (no counterpart row at all on the other side) is surfaced
// even when it's below MinimumFailure on the side it did run on. BigQuery has no SQL-level
// MinimumFailure filter, so such a test always reaches Go and is classified as
// MissingBasis/MissingSample there; without belowThresholdRescueBranch's "other side has no row"
// case, PostgreSQL would silently drop the row from both result maps instead.
func TestQueryTestStatus_OneSidedBelowThreshold(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-onesided", release, vc)

	sampleOnlyTest := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] sample-only below threshold test")
	baseOnlyTest := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] base-only below threshold test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-onesided")
	sampleOnlyTow := createTestOwnership(t, dbc, sampleOnlyTest.ID, &suite.ID, "openshift-tests:sample-only-below", "Storage", []string{"PVC"})
	baseOnlyTow := createTestOwnership(t, dbc, baseOnlyTest.ID, &suite.ID, "openshift-tests:base-only-below", "Storage", []string{"PVC"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// sampleOnlyTest: no base-side data at all; sample: 100 runs/98 success -> 2 failures < MinimumFailure=3
	createCumulativeSummary(t, dbc, sampleLookupStart, release, sampleOnlyTest.ID, job.ID, suite.ID, 100, 99, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, sampleOnlyTest.ID, job.ID, suite.ID, 200, 197, 0)

	// baseOnlyTest: no sample-side data at all; base: 100 runs/99 success -> 1 failure < MinimumFailure=3
	createCumulativeSummary(t, dbc, baseLookupStart, release, baseOnlyTest.ID, job.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, baseOnlyTest.ID, job.ID, suite.ID, 100, 99, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.AdvancedOption.MinimumFailure = 3
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	baseStatus, sampleStatus, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	sampleOnlyKey := crtest.KeyWithVariants{
		TestID:   sampleOnlyTow.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}
	sampleOnlyTS, ok := sampleStatus[sampleOnlyKey.Encode()]
	require.True(t, ok, "sample-only test below MinimumFailure with no base counterpart should be rescued")
	assert.Equal(t, 100, sampleOnlyTS.TotalCount)
	assert.Equal(t, 98, sampleOnlyTS.SuccessCount)
	_, inBase := baseStatus[sampleOnlyKey.Encode()]
	assert.False(t, inBase, "sample-only test should not appear in base results")

	baseOnlyKey := crtest.KeyWithVariants{
		TestID:   baseOnlyTow.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}
	baseOnlyTS, ok := baseStatus[baseOnlyKey.Encode()]
	require.True(t, ok, "base-only test below MinimumFailure with no sample counterpart should be rescued")
	assert.Equal(t, 100, baseOnlyTS.TotalCount)
	assert.Equal(t, 99, baseOnlyTS.SuccessCount)
	_, inSample := sampleStatus[baseOnlyKey.Encode()]
	assert.False(t, inSample, "base-only test should not appear in sample results")
}

// TestQueryTestStatus_IncludeAllTestsComponentScoped confirms that IncludeAllTests composes
// with a Component drill-down (TRT-2923): a both-sides-below-threshold test in the requested
// component is surfaced. The query returns both components (component filtering happens at
// the report generation level), but only the requested component's test will appear in the
// final report, proving component scoping is still respected despite the SQL returning all data.
func TestQueryTestStatus_IncludeAllTestsComponentScoped(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-scoped", release, vc)
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-scoped")

	storageTest := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] both below threshold storage test")
	storageTow := createTestOwnership(t, dbc, storageTest.ID, &suite.ID, "openshift-tests:both-below-storage", "Storage", []string{"PVC"})

	networkingTest := intutil.CreateTest(t, dbc, "openshift-tests:[sig-network] both below threshold networking test")
	networkingTow := createTestOwnership(t, dbc, networkingTest.ID, &suite.ID, "openshift-tests:both-below-networking", "Networking", []string{"Services"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	for _, testID := range []uint{storageTest.ID, networkingTest.ID} {
		// base: 100 runs/99 success -> 1 failure < MinimumFailure=3
		createCumulativeSummary(t, dbc, baseLookupStart, release, testID, job.ID, suite.ID, 0, 0, 0)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, testID, job.ID, suite.ID, 100, 99, 0)
		// sample: 100 runs/98 success -> 2 failures < MinimumFailure=3
		createCumulativeSummary(t, dbc, sampleLookupStart, release, testID, job.ID, suite.ID, 100, 99, 0)
		createCumulativeSummary(t, dbc, sampleLookupEnd, release, testID, job.ID, suite.ID, 200, 197, 0)
	}

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.AdvancedOption.MinimumFailure = 3
	opts.IncludeAllTests = true
	opts.TestIDOptions = []reqopts.TestIdentification{{Component: "Storage"}}
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	baseStatus, sampleStatus, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	storageKey := crtest.KeyWithVariants{
		TestID:   storageTow.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}
	_, inSample := sampleStatus[storageKey.Encode()]
	assert.True(t, inSample, "Storage test below MinimumFailure with IncludeAllTests should be surfaced")
	_, inBase := baseStatus[storageKey.Encode()]
	assert.True(t, inBase, "Storage test below MinimumFailure with IncludeAllTests should be surfaced")

	// With the component filter removed from the query level, both Storage and Networking tests
	// are returned by QueryTestStatus. The component filtering happens at the report generation level.
	networkingKey := crtest.KeyWithVariants{
		TestID:   networkingTow.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}
	_, inSampleOther := sampleStatus[networkingKey.Encode()]
	// Both tests are in the query results now (component filtering is applied later)
	assert.True(t, inSampleOther, "Networking test is also surfaced by the query with IncludeAllTests (component filtering happens later)")
	_, inBaseOther := baseStatus[networkingKey.Encode()]
	assert.True(t, inBaseOther, "Networking test is also surfaced by the query with IncludeAllTests (component filtering happens later)")
}

func TestQueryBaseTestStatus_GA(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.15"

	// GA date in the past
	gaDate := civil.Date{Year: 2024, Month: 3, Day: 1}
	createReleaseDefinition(t, dbc, release, &gaDate)

	gaEnd := utils.GAWindowEnd(gaDate)
	windowDays := 30
	gaStart := gaDate.AddDays(-windowDays)

	vcAWS := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	jobAWS := createProwJobWithVC(t, dbc, "periodic-ga-aws-ovn", release, vcAWS)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] GA PVC test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-ga")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:ga-pvc", "Storage", []string{"PVC"})

	// GA raw data: 50 runs, 45 passes, 2 flakes
	createGARawData(t, dbc, release, windowDays, test.ID, jobAWS.ID, suite.ID, 50, 45, 2)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.BaseRelease = reqopts.Release{
		Name:  release,
		Start: gaStart.In(time.UTC),
		End:   gaEnd.AddDays(-1).In(time.UTC),
	}
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	result, errs := provider.QueryBaseTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	key := crtest.KeyWithVariants{
		TestID:   "openshift-tests:ga-pvc",
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}
	ts, ok := result[key.Encode()]
	require.True(t, ok, "expected GA base test status")
	assert.Equal(t, 50, ts.TotalCount)
	assert.Equal(t, 45, ts.SuccessCount)
	assert.Equal(t, 2, ts.FlakeCount)
	assert.True(t, ts.LastFailure.IsZero(), "GA base path should not populate LastFailure")

	t.Run("GA drill-down with TestID", func(t *testing.T) {
		opts2 := opts
		opts2.TestIDOptions = []reqopts.TestIdentification{{
			TestID: "openshift-tests:ga-pvc",
		}}

		result2, errs := provider.QueryBaseTestStatus(context.Background(), opts2)
		require.Empty(t, errs)

		ts2, ok := result2[key.Encode()]
		require.True(t, ok, "TestID drill-down should return GA data for matching test")
		assert.Equal(t, 50, ts2.TotalCount)
	})

	t.Run("GA drill-down with non-matching TestID", func(t *testing.T) {
		opts3 := opts
		opts3.TestIDOptions = []reqopts.TestIdentification{{
			TestID: "openshift-tests:nonexistent",
		}}

		result3, errs := provider.QueryBaseTestStatus(context.Background(), opts3)
		require.Empty(t, errs)

		nonPlaceholders := filterPlaceholders(result3)
		assert.Empty(t, nonPlaceholders, "non-matching TestID should yield no results")
	})

	t.Run("release without GA date uses cumulative data", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.14"

		createReleaseDefinition(t, dbc, release, nil)

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-ga-nil-aws", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] GA nil date test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-ga-nil")
		createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:ga-nil", "Storage", []string{"PVC"})

		// Seed prefix-sum data for base period
		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 100, 90, 5)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		key := crtest.KeyWithVariants{
			TestID:   "openshift-tests:ga-nil",
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		ts, ok := result[key.Encode()]
		require.True(t, ok, "release without GA date should still return data")
		assert.Equal(t, 20, ts.TotalCount)
	})

	t.Run("release with future GA date uses cumulative data", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.20"

		futureGA := civil.Date{Year: 2030, Month: 1, Day: 1}
		createReleaseDefinition(t, dbc, release, &futureGA)

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-ga-future-aws", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] GA future date test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-ga-future")
		createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:ga-future", "Storage", []string{"PVC"})

		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 100, 90, 5)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		key := crtest.KeyWithVariants{
			TestID:   "openshift-tests:ga-future",
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		ts, ok := result[key.Encode()]
		require.True(t, ok, "release with future GA date should still return data")
		assert.Equal(t, 20, ts.TotalCount)
	})

	t.Run("release with non-standard GA window duration uses cumulative data", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.13"

		// Set GADate such that the window is 15 days (not in GAWindows: [1, 30, 90])
		gaDate := civil.Date{Year: 2024, Month: 6, Day: 1}
		createReleaseDefinition(t, dbc, release, &gaDate)

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-ga-nonstandard-aws", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] GA nonstandard window test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-ga-ns")
		createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:ga-nonstandard", "Storage", []string{"PVC"})

		// Base period: May 17 to June 2 (= GAWindowEnd for June 1)
		// windowDays = gaCivil.DaysSince(Start) = June1 - May17 = 15 (not in GAWindows)
		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 16}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 95, 88, 4)

		provider := postgres.NewPostgresProvider(dbc, nil)
		gaEnd := utils.GAWindowEnd(gaDate)
		opts := defaultReqOptions(release)
		opts.BaseRelease = reqopts.Release{
			Name:  release,
			Start: time.Date(2024, 5, 17, 0, 0, 0, 0, time.UTC),
			End:   gaEnd.AddDays(-1).In(time.UTC),
		}
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		key := crtest.KeyWithVariants{
			TestID:   "openshift-tests:ga-nonstandard",
			Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}
		ts, ok := result[key.Encode()]
		require.True(t, ok, "release with non-standard window should still return data")
		assert.Equal(t, 15, ts.TotalCount)
	})
}

func TestQuerySampleJobRunTestStatus(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vcAWS := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	vcGCP := createVariantCombination(t, dbc, []string{"Platform:gcp", "Network:sdn"})
	jobAWS := createProwJobWithVC(t, dbc, "periodic-jr-aws", release, vcAWS)
	jobGCP := createProwJobWithVC(t, dbc, "periodic-jr-gcp", release, vcGCP)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] JR PVC test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-jr")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:jr-pvc", "Storage", []string{"PVC"})

	ts1 := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	ts2 := time.Date(2024, 6, 6, 12, 0, 0, 0, time.UTC)
	ts3 := time.Date(2024, 6, 7, 12, 0, 0, 0, time.UTC)

	run1 := createProwJobRunForCR(t, dbc, jobAWS.ID, release, ts1)
	run2 := createProwJobRunForCR(t, dbc, jobAWS.ID, release, ts2)
	run3 := createProwJobRunForCR(t, dbc, jobGCP.ID, release, ts3)

	// status 1 = pass, 12 = fail, 13 = flake
	createProwJobRunTest(t, dbc, run1.ID, jobAWS.ID, test.ID, &suite.ID, 1, release, ts1)
	createProwJobRunTest(t, dbc, run2.ID, jobAWS.ID, test.ID, &suite.ID, 12, release, ts2)
	createProwJobRunTest(t, dbc, run3.ID, jobGCP.ID, test.ID, &suite.ID, 13, release, ts3)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.TestIDOptions = []reqopts.TestIdentification{{
		TestID: tow.UniqueID,
	}}

	t.Run("returns per-job-run test results", func(t *testing.T) {
		result, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts,
			map[string][]string{"Platform": {"aws", "gcp"}, "Network": {"ovn", "sdn"}},
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.Empty(t, errs)

		totalSummaries := 0
		totalJobRuns := 0
		for _, summaries := range result {
			totalSummaries += len(summaries)
			for _, s := range summaries {
				totalJobRuns += len(s.JobRuns)
			}
		}
		assert.Equal(t, 2, totalSummaries, "should have 2 summaries (one per job)")
		assert.Equal(t, 3, totalJobRuns, "should have 3 individual job runs across summaries")

		for _, summaries := range result {
			for _, s := range summaries {
				assert.Equal(t, tow.UniqueID, s.TestKey.TestID)
			}
		}
	})

	t.Run("RequestedVariants filtering", func(t *testing.T) {
		opts2 := opts
		opts2.TestIDOptions = []reqopts.TestIdentification{{
			TestID:            tow.UniqueID,
			RequestedVariants: map[string]string{"Platform": "aws"},
		}}

		result, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts2,
			map[string][]string{"Platform": {"aws", "gcp"}, "Network": {"ovn", "sdn"}},
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.Empty(t, errs)

		totalSummaries := 0
		totalJobRuns := 0
		for _, summaries := range result {
			totalSummaries += len(summaries)
			for _, s := range summaries {
				totalJobRuns += len(s.JobRuns)
			}
		}
		assert.Equal(t, 1, totalSummaries, "RequestedVariants=aws should produce 1 summary")
		assert.Equal(t, 2, totalJobRuns, "RequestedVariants=aws should include 2 aws runs")
	})

	t.Run("IncludeVariants filtering", func(t *testing.T) {
		result, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts,
			map[string][]string{"Platform": {"gcp"}},
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.Empty(t, errs)

		totalRows := 0
		for _, rows := range result {
			totalRows += len(rows)
		}
		assert.Equal(t, 1, totalRows, "IncludeVariants=gcp should only return gcp run")
	})

	t.Run("infrastructure failure runs excluded from results", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-jr-infra", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] infra exclusion test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-infra")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:infra-test", "Storage", []string{"PVC"})

		normalTS := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
		infraTS := time.Date(2024, 6, 6, 12, 0, 0, 0, time.UTC)

		normalRun := createProwJobRunForCR(t, dbc, job.ID, release, normalTS)
		infraRun := createProwJobRunForCR(t, dbc, job.ID, release, infraTS)
		setJobRunLabels(t, dbc, infraRun.ID, []string{"InfraFailure"})

		createProwJobRunTest(t, dbc, normalRun.ID, job.ID, test.ID, &suite.ID, 1, release, normalTS)
		createProwJobRunTest(t, dbc, infraRun.ID, job.ID, test.ID, &suite.ID, 12, release, infraTS)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID}}

		result, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts,
			map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}},
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.Empty(t, errs)

		totalRows := 0
		for _, rows := range result {
			totalRows += len(rows)
		}
		assert.Equal(t, 1, totalRows, "infrastructure failure run should be excluded")
	})

	t.Run("Jira component ID included in test details", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-jr-jira", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] jira component test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-jira")
		tow := createTestOwnershipFull(t, dbc, test.ID, &suite.ID, "openshift-tests:jira-test", "Storage", []string{"PVC"}, uintPtr(42))

		ts := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
		run := createProwJobRunForCR(t, dbc, job.ID, release, ts)
		createProwJobRunTest(t, dbc, run.ID, job.ID, test.ID, &suite.ID, 1, release, ts)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID}}

		result, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts,
			map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}},
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.Empty(t, errs)

		for _, rows := range result {
			for _, row := range rows {
				require.NotNil(t, row.JiraComponentID, "JiraComponentID should be populated")
				expected := new(big.Rat).SetUint64(42)
				assert.Equal(t, 0, row.JiraComponentID.Cmp(expected),
					"JiraComponentID should be big.Rat(42), got %s", row.JiraComponentID.RatString())
			}
		}
	})

	t.Run("historical regression window includes the last failure", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-jr-historical", release, vc)
		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] historical window test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-historical")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:historical", "Storage", []string{"PVC"})

		lastFailure := time.Date(2024, 6, 7, 23, 59, 30, 0, time.UTC)
		start, end := componentreadiness.HistoricalSampleWindow(lastFailure)
		require.Equal(t, time.Date(2024, 5, 31, 0, 0, 0, 0, time.UTC), start)
		require.Equal(t, time.Date(2024, 6, 8, 0, 0, 0, 0, time.UTC), end)

		// status 1 = pass, 12 = fail
		runs := []struct {
			timestamp time.Time
			status    int
		}{
			{start.Add(-time.Second), 12}, // the day before the window
			{start, 1},                    // first instant of the window
			{lastFailure, 12},             // the recorded last failure
			{end, 12},                     // the exclusive end belongs to the next day
		}
		for _, r := range runs {
			run := createProwJobRunForCR(t, dbc, job.ID, release, r.timestamp)
			createProwJobRunTest(t, dbc, run.ID, job.ID, test.ID, &suite.ID, r.status, release, r.timestamp)
		}

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.SampleRelease.Start, opts.SampleRelease.End = start, end
		opts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID}}

		result, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts,
			map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}, start, end)
		require.Empty(t, errs)

		// Pair each run's timestamp with its exact counts so a swapped status, or
		// a flake standing in for the pass, cannot satisfy the assertion.
		type runOutcome struct {
			timestamp time.Time
			successes int
			flakes    int
			failures  int
		}
		var outcomes []runOutcome
		for _, summaries := range result {
			for _, s := range summaries {
				for _, jr := range s.JobRuns {
					outcomes = append(outcomes, runOutcome{
						timestamp: jr.StartTime.UTC(),
						successes: jr.SuccessCount,
						flakes:    jr.FlakeCount,
						failures:  jr.TotalCount - jr.SuccessCount - jr.FlakeCount,
					})
				}
			}
		}
		expected := []runOutcome{
			{timestamp: start, successes: 1},
			{timestamp: lastFailure, failures: 1},
		}
		assert.ElementsMatch(t, expected, outcomes,
			"window must include a pass at its first instant and the last failure, and exclude the following midnight")
	})

	t.Run("release isolation", func(t *testing.T) {
		dbc := crTestDB(t)
		sampleRelease := "4.17"
		distractorRelease := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		sampleJob := createProwJobWithVC(t, dbc, "periodic-jr-sample", sampleRelease, vc)
		distractorJob := createProwJobWithVC(t, dbc, "periodic-jr-distractor", distractorRelease, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] JR release isolation")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-jr-ri")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:jr-ri", "Storage", []string{"PVC"})

		ts1 := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
		ts2 := time.Date(2024, 6, 6, 12, 0, 0, 0, time.UTC)

		sampleRun := createProwJobRunForCR(t, dbc, sampleJob.ID, sampleRelease, ts1)
		distractorRun := createProwJobRunForCR(t, dbc, distractorJob.ID, distractorRelease, ts2)

		createProwJobRunTest(t, dbc, sampleRun.ID, sampleJob.ID, test.ID, &suite.ID, 1, sampleRelease, ts1)
		createProwJobRunTest(t, dbc, distractorRun.ID, distractorJob.ID, test.ID, &suite.ID, 12, distractorRelease, ts2)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(sampleRelease)
		opts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID}}

		result, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts,
			map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}},
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.Empty(t, errs)

		totalRows := 0
		for _, rows := range result {
			totalRows += len(rows)
		}
		assert.Equal(t, 1, totalRows, "should only include job runs from the queried release")
	})
}

func TestQueryBaseJobRunTestStatus(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vcAWS := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	jobAWS := createProwJobWithVC(t, dbc, "periodic-base-jr-aws", release, vcAWS)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-network] Base JR test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-base-jr")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:base-jr", "Networking", []string{"Services"})

	ts1 := time.Date(2024, 5, 20, 12, 0, 0, 0, time.UTC)
	ts2 := time.Date(2024, 5, 25, 12, 0, 0, 0, time.UTC)

	run1 := createProwJobRunForCR(t, dbc, jobAWS.ID, release, ts1)
	run2 := createProwJobRunForCR(t, dbc, jobAWS.ID, release, ts2)

	createProwJobRunTest(t, dbc, run1.ID, jobAWS.ID, test.ID, &suite.ID, 1, release, ts1)
	createProwJobRunTest(t, dbc, run2.ID, jobAWS.ID, test.ID, &suite.ID, 12, release, ts2)

	// A non-GA base merges authoritative cumulative statistics with retained raw runs.
	createCumulativeSummary(t, dbc, civil.Date{Year: 2024, Month: 5, Day: 14}, release, test.ID, jobAWS.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, civil.Date{Year: 2024, Month: 6, Day: 1}, release, test.ID, jobAWS.ID, suite.ID, 2, 1, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.TestIDOptions = []reqopts.TestIdentification{{
		TestID: tow.UniqueID,
	}}
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	totalSummaries := 0
	totalJobRuns := 0
	for _, summaries := range result {
		totalSummaries += len(summaries)
		for _, s := range summaries {
			totalJobRuns += len(s.JobRuns)
		}
	}
	assert.Equal(t, 1, totalSummaries, "should have 1 summary for the single job")
	assert.Equal(t, 2, totalJobRuns, "should have 2 individual job runs in the summary")

	for _, summaries := range result {
		for _, s := range summaries {
			assert.Equal(t, tow.UniqueID, s.TestKey.TestID)
			assert.Equal(t, 2, s.Stats.Total(), "cumulative statistics are authoritative for the base window")
			assert.Equal(t, 1, s.Stats.SuccessCount)
			assert.Equal(t, 1, s.Stats.FailureCount)
			assert.Equal(t, 0, s.Stats.FlakeCount)
		}
	}
}

func TestTestDetailsUseStoredRunReleaseAfterJobReattribution(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"
	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-reattributed-release", release, vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests: reattributed job test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-reattributed")
	ownership := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:reattributed", "Networking", []string{"Services"})

	baseTime := time.Date(2024, 5, 20, 12, 0, 0, 0, time.UTC)
	sampleTime := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	baseRun := createProwJobRunForCR(t, dbc, job.ID, release, baseTime)
	baseRunID := strconv.FormatUint(uint64(baseRun.ID), 10)
	createProwJobRunTest(t, dbc, baseRun.ID, job.ID, test.ID, &suite.ID, 1, release, baseTime)
	createCumulativeSummary(t, dbc, civil.Date{Year: 2024, Month: 5, Day: 14}, release, test.ID, job.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, civil.Date{Year: 2024, Month: 6, Day: 1}, release, test.ID, job.ID, suite.ID, 1, 1, 0)
	baseDistractor := createProwJobRunForCR(t, dbc, job.ID, "4.17", baseTime.Add(time.Hour))
	baseDistractorRunID := strconv.FormatUint(uint64(baseDistractor.ID), 10)
	createProwJobRunTest(t, dbc, baseDistractor.ID, job.ID, test.ID, &suite.ID, 12, "4.17", baseDistractor.Timestamp)
	sampleRun := createProwJobRunForCR(t, dbc, job.ID, release, sampleTime)
	sampleRunID := strconv.FormatUint(uint64(sampleRun.ID), 10)
	createProwJobRunTest(t, dbc, sampleRun.ID, job.ID, test.ID, &suite.ID, 1, release, sampleTime)
	distractor := createProwJobRunForCR(t, dbc, job.ID, "4.17", sampleTime.Add(time.Hour))
	distractorRunID := strconv.FormatUint(uint64(distractor.ID), 10)
	createProwJobRunTest(t, dbc, distractor.ID, job.ID, test.ID, &suite.ID, 12, "4.17", distractor.Timestamp)
	distractorRunIDs := sets.New(baseDistractorRunID, distractorRunID)
	require.NoError(t, dbc.DB.Model(&models.ProwJob{}).Where("id = ?", job.ID).Update("release", "4.17").Error)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := testDetailsReqOptions(ownership.UniqueID, map[string]string{"Platform": "aws", "Network": "ovn"})
	base, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
	require.Empty(t, errs)
	baseStats := crtest.Stats{}
	for _, summaries := range base {
		for _, summary := range summaries {
			baseStats = baseStats.Add(summary.Stats, false)
		}
	}
	assert.Equal(t, 1, baseStats.Total(), "base statistics come from the cumulative summary, not the raw run")
	assert.Equal(t, 1, baseStats.SuccessCount)
	sample, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts, opts.VariantOption.IncludeVariants, opts.SampleRelease.Start, opts.SampleRelease.End)
	require.Empty(t, errs)
	for name, tc := range map[string]struct {
		result    map[string][]crstatus.TestDetailsSummary
		wantRunID string
	}{
		"base":   {result: base, wantRunID: baseRunID},
		"sample": {result: sample, wantRunID: sampleRunID},
	} {
		t.Run(name, func(t *testing.T) {
			gotRunIDs := sets.New[string]()
			for _, summaries := range tc.result {
				for _, summary := range summaries {
					for _, run := range summary.JobRuns {
						gotRunIDs.Insert(run.ProwJobRunID)
					}
				}
			}
			assert.Equal(t, sets.New(tc.wantRunID), gotRunIDs, "only the matching stored 4.16 run should be included")
			assert.Empty(t, gotRunIDs.Intersection(distractorRunIDs), "the 4.17 distractors should be excluded")
		})
	}
}

func TestQueryBaseJobRunTestStatus_AggregateFallback(t *testing.T) {
	t.Run("prefix-sum fallback when per-run data is absent", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-agg-f24-aws", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] agg fallback test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-agg")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:agg-fallback", "Storage", []string{"PVC"})

		// Base release: [2024-05-15, 2024-06-01)
		// lookupStart = 2024-05-14, lookupEnd = 2024-06-01
		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 100, 90, 5)
		// expected: runs=20, successes=15, flakes=2

		// No prow_job_run_tests rows created for this release

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			TestID:            tow.UniqueID,
			RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}}
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		totalRows := 0
		for _, rows := range result {
			totalRows += len(rows)
		}
		require.Equal(t, 1, totalRows, "should have 1 aggregate entry for the one job")

		normalizedJobName := utils.NormalizeProwJobName(job.Name)
		require.Contains(t, result, normalizedJobName, "aggregate rows remain keyed by normalized job name")
		for _, rows := range result {
			for _, row := range rows {
				assert.Equal(t, tow.UniqueID, row.TestKey.TestID)
				assert.Equal(t, job.Name, row.ProwJob, "aggregate rows retain the stored job name")
				assert.Equal(t, 20, row.Stats.Total(), "aggregate total should be prefix-sum delta")
				assert.Equal(t, 15, row.Stats.SuccessCount, "aggregate successes should be prefix-sum delta")
				assert.Equal(t, 2, row.Stats.FlakeCount, "aggregate flakes should be prefix-sum delta")
			}
		}
	})

	t.Run("GA fallback when per-run data is absent", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.15"

		gaDate := civil.Date{Year: 2024, Month: 3, Day: 1}
		createReleaseDefinition(t, dbc, release, &gaDate)

		gaEnd := utils.GAWindowEnd(gaDate)
		windowDays := 30
		gaStart := gaDate.AddDays(-windowDays)

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-ga-agg-aws", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] GA agg fallback test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-ga-agg")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:ga-agg-fallback", "Storage", []string{"PVC"})

		createGARawData(t, dbc, release, windowDays, test.ID, job.ID, suite.ID, 50, 45, 2)

		// No prow_job_run_tests rows

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.BaseRelease = reqopts.Release{
			Name:  release,
			Start: gaStart.In(time.UTC),
			End:   gaEnd.AddDays(-1).In(time.UTC),
		}
		opts.TestIDOptions = []reqopts.TestIdentification{{
			TestID:            tow.UniqueID,
			RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}}
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		totalRows := 0
		for _, rows := range result {
			totalRows += len(rows)
		}
		require.Equal(t, 1, totalRows, "should have 1 aggregate entry from GA data")

		for _, rows := range result {
			for _, row := range rows {
				assert.Equal(t, tow.UniqueID, row.TestKey.TestID)
				assert.Equal(t, 50, row.Stats.Total())
				assert.Equal(t, 45, row.Stats.SuccessCount)
				assert.Equal(t, 3, row.Stats.FailureCount)
				assert.Equal(t, 2, row.Stats.FlakeCount)
				assert.InDelta(t, 0.94, row.Stats.PassRate(false), 0.0001, "flakes count as passing for pass-rate calculations")
				assert.InDelta(t, 0.90, row.Stats.PassRate(true), 0.0001, "run display keeps flakes separate from successes")
			}
		}
	})

	t.Run("cumulative statistics are authoritative with raw runs attached", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-prec-aws", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] precedence test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-prec")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:precedence", "Storage", []string{"PVC"})

		// Create cumulative summaries (aggregate data)
		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 100, 90, 5)

		// Also create per-run data (prow_job_run_tests)
		ts1 := time.Date(2024, 5, 20, 12, 0, 0, 0, time.UTC)
		ts2 := time.Date(2024, 5, 25, 12, 0, 0, 0, time.UTC)
		run1 := createProwJobRunForCR(t, dbc, job.ID, release, ts1)
		run2 := createProwJobRunForCR(t, dbc, job.ID, release, ts2)
		createProwJobRunTest(t, dbc, run1.ID, job.ID, test.ID, &suite.ID, 1, release, ts1)
		createProwJobRunTest(t, dbc, run2.ID, job.ID, test.ID, &suite.ID, 12, release, ts2)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.SkipGABaseJobRuns = true // The GA-only optimization must not change non-GA details.
		opts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID}}
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		require.Len(t, result, 1, "raw and aggregate data for the same test key should remain one job entry")
		summaries := result[utils.NormalizeProwJobName(job.Name)]
		require.Len(t, summaries, 1, "cumulative and raw data for one job should merge into a single summary")
		assert.Equal(t, 20, summaries[0].Stats.Total(), "summary statistics come from the cumulative prefix sum")
		assert.Equal(t, 15, summaries[0].Stats.SuccessCount)
		assert.Equal(t, 3, summaries[0].Stats.FailureCount)
		assert.Equal(t, 2, summaries[0].Stats.FlakeCount)
		assert.Len(t, summaries[0].JobRuns, 2, "retained raw runs are attached to the cumulative summary")
	})

	t.Run("lifecycle series do not cross-multiply", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-lifecycle-aws", release, vc)
		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] lifecycle series test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-lifecycle")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:lifecycle", "Storage", []string{"PVC"})

		// Two lifecycle series for the same test, job, and suite. The prefix-sum
		// self-join must pair each end row only with the start row of its own
		// lifecycle, or the counts double.
		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 0, 0, 0, withLifecycle("blocking"))
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 10, 8, 1, withLifecycle("blocking"))
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 0, 0, 0, withLifecycle("informing"))
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 4, 3, 0, withLifecycle("informing"))

		ts := time.Date(2024, 5, 20, 12, 0, 0, 0, time.UTC)
		run := createProwJobRunForCR(t, dbc, job.ID, release, ts)
		createProwJobRunTest(t, dbc, run.ID, job.ID, test.ID, &suite.ID, 1, release, ts)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID}}
		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}

		result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
		require.Empty(t, errs)
		summaries := result[utils.NormalizeProwJobName(job.Name)]
		require.Len(t, summaries, 1)
		assert.Equal(t, 14, summaries[0].Stats.Total(), "blocking and informing deltas sum once each")
		assert.Equal(t, 11, summaries[0].Stats.SuccessCount)
		assert.Equal(t, 2, summaries[0].Stats.FailureCount)
		assert.Equal(t, 1, summaries[0].Stats.FlakeCount)
		assert.Len(t, summaries[0].JobRuns, 1)
	})

	t.Run("variant filtering applied in fallback", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vcAWS := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		vcGCP := createVariantCombination(t, dbc, []string{"Platform:gcp", "Network:sdn"})
		jobAWS := createProwJobWithVC(t, dbc, "periodic-vf-aws", release, vcAWS)
		jobGCP := createProwJobWithVC(t, dbc, "periodic-vf-gcp", release, vcGCP)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] variant filter test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-vf")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:variant-filter", "Storage", []string{"PVC"})

		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}

		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, jobAWS.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, jobAWS.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, jobGCP.ID, suite.ID, 40, 35, 1)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, jobGCP.ID, suite.ID, 60, 50, 3)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			TestID:            tow.UniqueID,
			RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}}
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		totalRows := 0
		for _, rows := range result {
			totalRows += len(rows)
		}
		assert.Equal(t, 1, totalRows, "only aws+ovn job should be returned")

		for _, rows := range result {
			for _, row := range rows {
				assert.Equal(t, 20, row.Stats.Total(), "should only contain aws job data")
			}
		}
	})

	t.Run("RequestedVariants filtering applied in fallback", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vcAWSOvn := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		vcAWSSdn := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:sdn"})
		jobOvn := createProwJobWithVC(t, dbc, "periodic-rv-ovn", release, vcAWSOvn)
		jobSdn := createProwJobWithVC(t, dbc, "periodic-rv-sdn", release, vcAWSSdn)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] requested variants test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-rv")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:req-variants", "Storage", []string{"PVC"})

		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}

		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, jobOvn.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, jobOvn.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, jobSdn.ID, suite.ID, 40, 35, 1)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, jobSdn.ID, suite.ID, 60, 50, 3)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			TestID:            tow.UniqueID,
			RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}}
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn", "sdn"},
		}

		result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		totalRows := 0
		for _, rows := range result {
			totalRows += len(rows)
		}
		assert.Equal(t, 1, totalRows, "RequestedVariants should narrow to ovn only")

		for _, rows := range result {
			for _, row := range rows {
				assert.Equal(t, "ovn", row.TestKey.Variants["Network"],
					"only ovn variant should be returned")
			}
		}
	})

	t.Run("multiple jobs aggregated separately", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job1 := createProwJobWithVC(t, dbc, "periodic-multi-aws-1", release, vc)
		job2 := createProwJobWithVC(t, dbc, "periodic-multi-aws-2", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] multi job test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-mj")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:multi-job", "Storage", []string{"PVC"})

		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}

		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job1.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job1.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job2.ID, suite.ID, 40, 35, 1)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job2.ID, suite.ID, 60, 50, 3)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			TestID:            tow.UniqueID,
			RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}}
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		assert.Len(t, result, 2, "should have 2 separate job entries")

		normalizedJob1 := utils.NormalizeProwJobName("periodic-multi-aws-1")
		normalizedJob2 := utils.NormalizeProwJobName("periodic-multi-aws-2")

		rows1, ok := result[normalizedJob1]
		require.True(t, ok, "should have entry for job1")
		assert.Len(t, rows1, 1)
		assert.Equal(t, 20, rows1[0].Stats.Total())

		rows2, ok := result[normalizedJob2]
		require.True(t, ok, "should have entry for job2")
		assert.Len(t, rows2, 1)
		assert.Equal(t, 20, rows2[0].Stats.Total())
	})

	t.Run("aggregate fallback rows have no individual run data", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-flag-aws", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] aggregate no-run-id test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-flag")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:flag-test", "Storage", []string{"PVC"})

		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 100, 90, 5)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			TestID:            tow.UniqueID,
			RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}}
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
		require.Empty(t, errs)
		require.Len(t, result, 1, "should have 1 job entry")

		for _, summaries := range result {
			for _, summary := range summaries {
				assert.Empty(t, summary.JobRuns, "aggregate rows should have no individual job runs")
			}
		}
	})

	t.Run("per-run rows have individual run data", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-notflag-aws", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] per-run has-run-id test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-notflag")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:notflag-test", "Storage", []string{"PVC"})

		ts := time.Date(2024, 5, 20, 12, 0, 0, 0, time.UTC)
		run := createProwJobRunForCR(t, dbc, job.ID, release, ts)
		createProwJobRunTest(t, dbc, run.ID, job.ID, test.ID, &suite.ID, 1, release, ts)
		createCumulativeSummary(t, dbc, civil.Date{Year: 2024, Month: 5, Day: 14}, release, test.ID, job.ID, suite.ID, 0, 0, 0)
		createCumulativeSummary(t, dbc, civil.Date{Year: 2024, Month: 6, Day: 1}, release, test.ID, job.ID, suite.ID, 1, 1, 0)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID}}
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
		require.Empty(t, errs)
		require.Len(t, result, 1)

		for _, summaries := range result {
			for _, summary := range summaries {
				assert.Equal(t, 1, summary.Stats.Total(), "stats still come from the cumulative summary")
				assert.NotEmpty(t, summary.JobRuns, "per-run summaries must have individual job runs")
			}
		}
	})

	t.Run("no-suite test ownership uses suite_id zero fallback", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-nosuite-aws", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] no suite test")
		tow := createTestOwnership(t, dbc, test.ID, nil, "openshift-tests:no-suite", "Storage", []string{"PVC"})

		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, 0, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, 0, 100, 90, 5)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			TestID:            tow.UniqueID,
			RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}}
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		totalRows := 0
		for _, rows := range result {
			totalRows += len(rows)
		}
		require.Equal(t, 1, totalRows, "should match cumulative summary with suite_id=0 when ownership has nil suite")

		for _, rows := range result {
			for _, row := range rows {
				assert.Equal(t, 20, row.Stats.Total())
				assert.Equal(t, 15, row.Stats.SuccessCount)
				assert.Equal(t, 2, row.Stats.FlakeCount)
			}
		}
	})

	t.Run("zero-delta rows excluded by HAVING filter", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		jobActive := createProwJobWithVC(t, dbc, "periodic-having-active", release, vc)
		jobIdle := createProwJobWithVC(t, dbc, "periodic-having-idle", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] having filter test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-having")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:having-filter", "Storage", []string{"PVC"})

		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}

		// Active job: has activity in the window (delta > 0)
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, jobActive.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, jobActive.ID, suite.ID, 100, 90, 5)

		// Idle job: identical prefix sums at start and end (delta = 0, no runs in window)
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, jobIdle.ID, suite.ID, 50, 45, 2)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, jobIdle.ID, suite.ID, 50, 45, 2)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			TestID:            tow.UniqueID,
			RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}}
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		totalRows := 0
		for _, rows := range result {
			totalRows += len(rows)
		}
		assert.Equal(t, 1, totalRows, "only the active job should be returned; idle job with zero delta should be filtered out")

		for _, rows := range result {
			for _, row := range rows {
				assert.Equal(t, 20, row.Stats.Total(), "only the active job's delta should appear")
			}
		}
	})

	t.Run("test metadata populated in fallback results", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-meta-aws", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] metadata fallback test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-meta")
		tow := createTestOwnershipFull(t, dbc, test.ID, &suite.ID, "openshift-tests:meta-fallback", "Storage", []string{"PVC"}, uintPtr(42))

		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 100, 90, 5)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.TestIDOptions = []reqopts.TestIdentification{{
			TestID:            tow.UniqueID,
			RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"},
		}}
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
			"Network":  {"ovn"},
		}

		result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		totalRows := 0
		for _, rows := range result {
			totalRows += len(rows)
		}
		require.Equal(t, 1, totalRows, "should have 1 aggregate entry")

		for _, rows := range result {
			for _, row := range rows {
				assert.Equal(t, test.Name, row.TestName, "TestName should be populated")
				assert.Equal(t, "Storage", row.JiraComponent, "JiraComponent should be populated")
				require.NotNil(t, row.JiraComponentID, "JiraComponentID should be populated")
				expected := new(big.Rat).SetUint64(42)
				assert.Equal(t, 0, row.JiraComponentID.Cmp(expected),
					"JiraComponentID should be 42, got %s", row.JiraComponentID.RatString())
			}
		}
	})
}

func TestQueryJobVariants(t *testing.T) {
	dbc := crTestDB(t)

	jobs := []models.ProwJob{
		{Name: "periodic-e2e-aws-ovn-ha", Release: "4.16", Variants: pq.StringArray{"Platform:aws", "Network:ovn", "Topology:ha"}},
		{Name: "periodic-e2e-gcp-sdn-single", Release: "4.16", Variants: pq.StringArray{"Platform:gcp", "Network:sdn", "Topology:single"}},
		{Name: "periodic-e2e-aws-sdn-ha", Release: "4.16", Variants: pq.StringArray{"Platform:aws", "Network:sdn", "Topology:ha"}},
	}
	for i := range jobs {
		require.NoError(t, dbc.DB.Create(&jobs[i]).Error)
	}

	provider := postgres.NewPostgresProvider(dbc, nil)

	result, errs := provider.QueryJobVariants(context.Background(), reqopts.RequestOptions{})
	require.Empty(t, errs)

	// Check Platform values
	platforms, ok := result.Variants["Platform"]
	require.True(t, ok, "should have Platform key")
	assert.Equal(t, []string{"aws", "gcp"}, platforms, "Platform values should be sorted and deduplicated")

	// Check Network values
	networks, ok := result.Variants["Network"]
	require.True(t, ok, "should have Network key")
	assert.Equal(t, []string{"ovn", "sdn"}, networks)

	// Check Topology values
	topologies, ok := result.Variants["Topology"]
	require.True(t, ok, "should have Topology key")
	assert.Equal(t, []string{"ha", "single"}, topologies)
}

func TestQueryJobRuns(t *testing.T) {
	t.Run("only periodic, release, and aggregator jobs included", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vcAWS := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})

		periodicJob := createProwJobWithVC(t, dbc, "periodic-ci-aws-test", release, vcAWS)
		releaseJob := createProwJobWithVC(t, dbc, "release-ci-aws-test", release, vcAWS)
		pullJob := createProwJobWithVC(t, dbc, "pull-ci-aws-test", release, vcAWS)

		ts1 := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
		ts2 := time.Date(2024, 6, 6, 12, 0, 0, 0, time.UTC)
		ts3 := time.Date(2024, 6, 7, 12, 0, 0, 0, time.UTC)

		// periodic: 2 runs, 1 success
		createProwJobRunForCR(t, dbc, periodicJob.ID, release, ts1)
		r2 := createProwJobRunForCR(t, dbc, periodicJob.ID, release, ts2)
		require.NoError(t, dbc.DB.Model(&r2).Updates(map[string]any{"succeeded": false, "failed": true}).Error)

		// release: 1 run, 1 success
		createProwJobRunForCR(t, dbc, releaseJob.ID, release, ts1)

		// pull: 1 run (should be excluded by prefix filter)
		createProwJobRunForCR(t, dbc, pullJob.ID, release, ts3)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)

		result, err := provider.QueryJobRuns(context.Background(), opts, release,
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.NoError(t, err)

		assert.Contains(t, result, "periodic-ci-aws-test")
		assert.Contains(t, result, "release-ci-aws-test")
		assert.NotContains(t, result, "pull-ci-aws-test", "pull request jobs should be excluded")

		periodic := result["periodic-ci-aws-test"]
		assert.Equal(t, 2, periodic.TotalRuns)
		assert.Equal(t, 1, periodic.SuccessfulRuns)
		assert.InDelta(t, 50.0, periodic.PassRate, 0.01)

		releaseStats := result["release-ci-aws-test"]
		assert.Equal(t, 1, releaseStats.TotalRuns)
		assert.Equal(t, 1, releaseStats.SuccessfulRuns)
		assert.InDelta(t, 100.0, releaseStats.PassRate, 0.01)
	})

	t.Run("variant filtering", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vcAWS := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		vcGCP := createVariantCombination(t, dbc, []string{"Platform:gcp", "Network:sdn"})

		awsJob := createProwJobWithVC(t, dbc, "periodic-ci-aws-vf", release, vcAWS)
		gcpJob := createProwJobWithVC(t, dbc, "periodic-ci-gcp-vf", release, vcGCP)

		ts := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
		createProwJobRunForCR(t, dbc, awsJob.ID, release, ts)
		createProwJobRunForCR(t, dbc, gcpJob.ID, release, ts)

		provider := postgres.NewPostgresProvider(dbc, nil)
		opts := defaultReqOptions(release)
		opts.VariantOption.IncludeVariants = map[string][]string{
			"Platform": {"aws"},
		}

		result, err := provider.QueryJobRuns(context.Background(), opts, release,
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.NoError(t, err)

		assert.Contains(t, result, "periodic-ci-aws-vf")
		assert.NotContains(t, result, "periodic-ci-gcp-vf", "gcp job should be filtered out by IncludeVariants")
	})
}

func TestQueryUniqueVariantValues(t *testing.T) {
	dbc := crTestDB(t)

	jobs := []models.ProwJob{
		{Name: "periodic-uv-aws", Variants: pq.StringArray{"Platform:aws", "Network:ovn", "Architecture:amd64"}},
		{Name: "periodic-uv-gcp", Variants: pq.StringArray{"Platform:gcp", "Network:sdn", "Architecture:arm64"}},
	}
	for i := range jobs {
		require.NoError(t, dbc.DB.Create(&jobs[i]).Error)
	}

	provider := postgres.NewPostgresProvider(dbc, nil)

	t.Run("nested returns key names", func(t *testing.T) {
		result, err := provider.QueryUniqueVariantValues(context.Background(), reqopts.RequestOptions{}, "", true)
		require.NoError(t, err)
		assert.Equal(t, []string{"Architecture", "Network", "Platform"}, result)
	})

	t.Run("field maps to variant key", func(t *testing.T) {
		result, err := provider.QueryUniqueVariantValues(context.Background(), reqopts.RequestOptions{}, "platform", false)
		require.NoError(t, err)
		assert.Equal(t, []string{"aws", "gcp"}, result)
	})

	t.Run("arch field maps to Architecture", func(t *testing.T) {
		result, err := provider.QueryUniqueVariantValues(context.Background(), reqopts.RequestOptions{}, "arch", false)
		require.NoError(t, err)
		assert.Equal(t, []string{"amd64", "arm64"}, result)
	})

	t.Run("unknown field returns empty", func(t *testing.T) {
		result, err := provider.QueryUniqueVariantValues(context.Background(), reqopts.RequestOptions{}, "unknown", false)
		require.NoError(t, err)
		assert.Empty(t, result)
	})
}

func TestQueryJobVariantValues(t *testing.T) {
	dbc := crTestDB(t)

	job1 := models.ProwJob{Name: "periodic-jvv-aws", Variants: pq.StringArray{"Platform:aws", "Network:ovn", "Topology:ha"}}
	job2 := models.ProwJob{Name: "periodic-jvv-gcp", Variants: pq.StringArray{"Platform:gcp", "Network:sdn", "Topology:single"}}
	require.NoError(t, dbc.DB.Create(&job1).Error)
	require.NoError(t, dbc.DB.Create(&job2).Error)

	provider := postgres.NewPostgresProvider(dbc, nil)

	t.Run("returns all variants for given jobs", func(t *testing.T) {
		result, err := provider.QueryJobVariantValues(context.Background(), reqopts.RequestOptions{},
			[]string{"periodic-jvv-aws", "periodic-jvv-gcp"}, nil)
		require.NoError(t, err)

		assert.Equal(t, map[string]string{"Platform": "aws", "Network": "ovn", "Topology": "ha"}, result["periodic-jvv-aws"])
		assert.Equal(t, map[string]string{"Platform": "gcp", "Network": "sdn", "Topology": "single"}, result["periodic-jvv-gcp"])
	})

	t.Run("variantKeys filter", func(t *testing.T) {
		result, err := provider.QueryJobVariantValues(context.Background(), reqopts.RequestOptions{},
			[]string{"periodic-jvv-aws"}, []string{"Platform"})
		require.NoError(t, err)

		assert.Equal(t, map[string]string{"Platform": "aws"}, result["periodic-jvv-aws"])
	})

	t.Run("empty jobNames returns empty map", func(t *testing.T) {
		result, err := provider.QueryJobVariantValues(context.Background(), reqopts.RequestOptions{}, nil, nil)
		require.NoError(t, err)
		assert.Empty(t, result)
	})
}

func TestLookupJobVariants(t *testing.T) {
	dbc := crTestDB(t)

	job := models.ProwJob{Name: "periodic-ljv-aws", Variants: pq.StringArray{"Platform:aws", "Network:ovn"}}
	require.NoError(t, dbc.DB.Create(&job).Error)

	provider := postgres.NewPostgresProvider(dbc, nil)
	result, err := provider.LookupJobVariants(context.Background(), reqopts.RequestOptions{}, "periodic-ljv-aws")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"Platform": "aws", "Network": "ovn"}, result)
}

func TestQueryReleases(t *testing.T) {
	dbc := crTestDB(t)

	earlier := civil.Date{Year: 2023, Month: 6, Day: 1}
	later := civil.Date{Year: 2024, Month: 6, Day: 1}
	gaDate := civil.Date{Year: 2024, Month: 3, Day: 1}

	rd1 := models.ReleaseDefinition{
		Release:              "4.15",
		Status:               "GA",
		GADate:               &gaDate,
		PreviousRelease:      "4.14",
		Product:              "OCP",
		DevelopmentStartDate: &earlier,
	}
	rd2 := models.ReleaseDefinition{
		Release:              "4.16",
		Status:               "Development",
		PreviousRelease:      "4.15",
		Product:              "OCP",
		DevelopmentStartDate: &later,
	}
	require.NoError(t, dbc.DB.Create(&rd1).Error)
	require.NoError(t, dbc.DB.Create(&rd2).Error)

	provider := postgres.NewPostgresProvider(dbc, nil)
	releases, err := provider.QueryReleases(context.Background())
	require.NoError(t, err)
	require.Len(t, releases, 2)

	// Ordered by DevelopmentStartDate DESC, so 4.16 first
	assert.Equal(t, "4.16", releases[0].Release)
	assert.Equal(t, "Development", releases[0].Status)
	assert.Nil(t, releases[0].GADate)
	assert.Equal(t, "4.15", releases[0].PreviousRelease)
	assert.Equal(t, "OCP", releases[0].Product)

	assert.Equal(t, "4.15", releases[1].Release)
	assert.Equal(t, "GA", releases[1].Status)
	require.NotNil(t, releases[1].GADate)
	assert.Equal(t, gaDate, *releases[1].GADate)
}

func TestQueryReleaseDates(t *testing.T) {
	dbc := crTestDB(t)

	gaDate := civil.Date{Year: 2024, Month: 3, Day: 1}
	devStart := civil.Date{Year: 2023, Month: 6, Day: 1}
	devStartNoGA := civil.Date{Year: 2024, Month: 6, Day: 1}

	rdWithGA := models.ReleaseDefinition{
		Release:              "4.15",
		GADate:               &gaDate,
		DevelopmentStartDate: &devStart,
		Product:              "OCP",
	}
	rdWithoutGA := models.ReleaseDefinition{
		Release:              "4.16",
		DevelopmentStartDate: &devStartNoGA,
		Product:              "OCP",
	}
	require.NoError(t, dbc.DB.Create(&rdWithGA).Error)
	require.NoError(t, dbc.DB.Create(&rdWithoutGA).Error)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := reqopts.RequestOptions{}
	timeRanges, errs := provider.QueryReleaseDates(context.Background(), opts)
	require.Empty(t, errs)
	require.Len(t, timeRanges, 2)

	var withGA, withoutGA *crtest.ReleaseTimeRange
	for i := range timeRanges {
		switch timeRanges[i].Release {
		case "4.15":
			withGA = &timeRanges[i]
		case "4.16":
			withoutGA = &timeRanges[i]
		}
	}

	require.NotNil(t, withGA, "release 4.15 should be in results")
	require.NotNil(t, withGA.Start, "release with GADate should have Start")
	require.NotNil(t, withGA.End, "release with GADate should have End")
	assert.Equal(t, gaDate.In(time.UTC), *withGA.End, "End should be the GA date")

	require.NotNil(t, withoutGA, "release 4.16 should be in results")
	assert.Nil(t, withoutGA.Start, "release without GADate should have nil Start")
	assert.Nil(t, withoutGA.End, "release without GADate should have nil End")
}

func TestGAPathAggregatesMultipleJobs(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.15"

	gaDate := civil.Date{Year: 2024, Month: 3, Day: 1}
	createReleaseDefinition(t, dbc, release, &gaDate)

	gaEnd := utils.GAWindowEnd(gaDate)
	windowDays := 30
	gaStart := gaDate.AddDays(-windowDays)

	vc1 := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	vc2 := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:sdn"})
	job1 := createProwJobWithVC(t, dbc, "periodic-ga-multi-1", release, vc1)
	job2 := createProwJobWithVC(t, dbc, "periodic-ga-multi-2", release, vc2)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] GA multi-job test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-ga-mj")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:ga-multi", "Storage", []string{"PVC"})

	// Two jobs contribute GA data for the same test on the same variant group (when grouped by Platform only)
	createGARawData(t, dbc, release, windowDays, test.ID, job1.ID, suite.ID, 30, 25, 2)
	createGARawData(t, dbc, release, windowDays, test.ID, job2.ID, suite.ID, 20, 18, 1)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.BaseRelease = reqopts.Release{
		Name:  release,
		Start: gaStart.In(time.UTC),
		End:   gaEnd.AddDays(-1).In(time.UTC),
	}
	opts.VariantOption.DBGroupBy = sets.New[string]("Platform")
	opts.VariantOption.ColumnGroupBy = sets.New[string]("Platform")
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
	}

	result, errs := provider.QueryBaseTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	key := crtest.KeyWithVariants{
		TestID:   "openshift-tests:ga-multi",
		Variants: map[string]string{"Platform": "aws"},
	}
	ts, ok := result[key.Encode()]
	require.True(t, ok, "GA path should return aggregated data from multiple jobs")
	assert.Equal(t, 50, ts.TotalCount, "runs should aggregate: 30 + 20")
	assert.Equal(t, 43, ts.SuccessCount, "successes should aggregate: 25 + 18")
	assert.Equal(t, 3, ts.FlakeCount, "flakes should aggregate: 2 + 1")
}

func TestMultipleTestsInSameComponent(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-multi", release, vc)

	testA := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] PVC create")
	testB := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] PVC expand")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-multi")

	towA := createTestOwnership(t, dbc, testA.ID, &suite.ID, "openshift-tests:pvc-create", "Storage", []string{"PVC"})
	towB := createTestOwnership(t, dbc, testB.ID, &suite.ID, "openshift-tests:pvc-expand", "Storage", []string{"PVC"})

	startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
	endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

	// testA: runs=10, successes=9, flakes=0 -> failures=1 (90% pass rate)
	createCumulativeSummary(t, dbc, startMinus1, release, testA.ID, job.ID, suite.ID, 100, 90, 5)
	createCumulativeSummary(t, dbc, endMinus1, release, testA.ID, job.ID, suite.ID, 110, 99, 5)

	// testB: runs=10, successes=5, flakes=0 -> failures=5 (50% pass rate)
	createCumulativeSummary(t, dbc, startMinus1, release, testB.ID, job.ID, suite.ID, 50, 40, 2)
	createCumulativeSummary(t, dbc, endMinus1, release, testB.ID, job.ID, suite.ID, 60, 45, 2)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)

	opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
	_, result, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	keyA := crtest.KeyWithVariants{
		TestID:   towA.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}
	keyB := crtest.KeyWithVariants{
		TestID:   towB.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}

	tsA, ok := result[keyA.Encode()]
	require.True(t, ok, "testA should appear independently")
	assert.Equal(t, 10, tsA.TotalCount)
	assert.Equal(t, 9, tsA.SuccessCount)
	assert.Equal(t, "Storage", tsA.Component)

	tsB, ok := result[keyB.Encode()]
	require.True(t, ok, "testB should appear independently")
	assert.Equal(t, 10, tsB.TotalCount)
	assert.Equal(t, 5, tsB.SuccessCount)
	assert.Equal(t, "Storage", tsB.Component)
}

func TestBaseAggregatesMultipleJobsInSameVariantGroup(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc1 := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	vc2 := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:sdn"})
	job1 := createProwJobWithVC(t, dbc, "periodic-base-agg-1", release, vc1)
	job2 := createProwJobWithVC(t, dbc, "periodic-base-agg-2", release, vc2)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] base agg test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-bagg")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:base-agg", "Storage", []string{"PVC"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}

	// job1: delta runs=20, successes=15, flakes=2
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job1.ID, suite.ID, 80, 75, 3)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job1.ID, suite.ID, 100, 90, 5)

	// job2: delta runs=10, successes=8, flakes=1
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job2.ID, suite.ID, 40, 35, 1)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job2.ID, suite.ID, 50, 43, 2)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.VariantOption.DBGroupBy = sets.New[string]("Platform")
	opts.VariantOption.ColumnGroupBy = sets.New[string]("Platform")
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
	}

	result, errs := provider.QueryBaseTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	key := crtest.KeyWithVariants{
		TestID:   "openshift-tests:base-agg",
		Variants: map[string]string{"Platform": "aws"},
	}
	ts, ok := result[key.Encode()]
	require.True(t, ok, "base should aggregate data from multiple jobs in same variant group")
	assert.Equal(t, 30, ts.TotalCount, "runs should aggregate: 20 + 10")
	assert.Equal(t, 23, ts.SuccessCount, "successes should aggregate: 15 + 8")
	assert.Equal(t, 3, ts.FlakeCount, "flakes should aggregate: 2 + 1")
}

func TestTestDetailStatusMapping(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-status-map", release, vc)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] status mapping test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-sm")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:status-map", "Storage", []string{"PVC"})

	passTS := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	failTS := time.Date(2024, 6, 6, 12, 0, 0, 0, time.UTC)
	flakeTS := time.Date(2024, 6, 7, 12, 0, 0, 0, time.UTC)

	passRun := createProwJobRunForCR(t, dbc, job.ID, release, passTS)
	failRun := createProwJobRunForCR(t, dbc, job.ID, release, failTS)
	flakeRun := createProwJobRunForCR(t, dbc, job.ID, release, flakeTS)

	createProwJobRunTest(t, dbc, passRun.ID, job.ID, test.ID, &suite.ID, 1, release, passTS)
	createProwJobRunTest(t, dbc, failRun.ID, job.ID, test.ID, &suite.ID, 12, release, failTS)
	createProwJobRunTest(t, dbc, flakeRun.ID, job.ID, test.ID, &suite.ID, 13, release, flakeTS)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID}}

	result, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts,
		map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}},
		opts.SampleRelease.Start, opts.SampleRelease.End)
	require.Empty(t, errs)

	var summaries []crstatus.TestDetailsSummary
	for _, jobSummaries := range result {
		summaries = append(summaries, jobSummaries...)
	}
	require.Len(t, summaries, 1, "all runs for same test+job should summarize into 1 entry")

	summary := summaries[0]
	// Summary statistics use mutually exclusive counts; only the individual run
	// display projects a flake as a success.
	assert.Equal(t, 3, summary.Stats.Total(), "summary stats count each run once")
	assert.Equal(t, 1, summary.Stats.SuccessCount, "only the pass run is a success in summary stats")
	assert.Equal(t, 1, summary.Stats.FailureCount, "1 failure run in summary stats")
	assert.Equal(t, 1, summary.Stats.FlakeCount, "1 flake run in summary stats")
	assert.InDelta(t, 1.0/3.0, summary.Stats.PassRate(true), 0.0001, "flake counts as a failure when FlakeAsFailure is set")
	assert.InDelta(t, 2.0/3.0, summary.Stats.PassRate(false), 0.0001, "flake counts as passing by default")
	require.Len(t, summary.JobRuns, 3, "should have 3 individual job runs")

	passDetail := summary.JobRuns[0]
	assert.Equal(t, 1, passDetail.TotalCount)
	assert.Equal(t, 1, passDetail.SuccessCount, "pass: SuccessCount should be 1")
	assert.Equal(t, 0, passDetail.FlakeCount, "pass: FlakeCount should be 0")

	failDetail := summary.JobRuns[1]
	assert.Equal(t, 1, failDetail.TotalCount)
	assert.Equal(t, 0, failDetail.SuccessCount, "fail: SuccessCount should be 0")
	assert.Equal(t, 0, failDetail.FlakeCount, "fail: FlakeCount should be 0")

	flakeDetail := summary.JobRuns[2]
	assert.Equal(t, 1, flakeDetail.TotalCount)
	assert.Equal(t, 0, flakeDetail.SuccessCount, "flake: SuccessCount should be 0, matching BigQuery detail counts")
	assert.Equal(t, 1, flakeDetail.FlakeCount, "flake: FlakeCount should be 1")
}

func TestJobNameNormalizationKeepsStoredJobIdentity(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	// Two jobs whose names differ only by version number, which normalizes to the same key
	job416 := createProwJobWithVC(t, dbc, "periodic-ci-4.16-e2e-aws", release, vc)
	job417 := createProwJobWithVC(t, dbc, "periodic-ci-4.17-e2e-aws", release, vc)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] normalization test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-norm")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:norm-test", "Storage", []string{"PVC"})

	ts1 := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	ts2 := time.Date(2024, 6, 6, 12, 0, 0, 0, time.UTC)

	run1 := createProwJobRunForCR(t, dbc, job416.ID, release, ts1)
	run2 := createProwJobRunForCR(t, dbc, job417.ID, release, ts2)

	createProwJobRunTest(t, dbc, run1.ID, job416.ID, test.ID, &suite.ID, 1, release, ts1)
	createProwJobRunTest(t, dbc, run2.ID, job417.ID, test.ID, &suite.ID, 12, release, ts2)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID}}

	result, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts,
		map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}},
		opts.SampleRelease.Start, opts.SampleRelease.End)
	require.Empty(t, errs)

	// Both "periodic-ci-4.16-e2e-aws" and "periodic-ci-4.17-e2e-aws" normalize to
	// "periodic-ci-X.X-e2e-aws", but the separately stored jobs must stay distinct
	// so run metadata is not attributed to the wrong job.
	normalizedKey := utils.NormalizeProwJobName("periodic-ci-4.16-e2e-aws")
	summaries, ok := result[normalizedKey]
	require.True(t, ok, "both job runs should be grouped under normalized name %q", normalizedKey)
	require.Len(t, summaries, 2, "each stored job should have its own summary within the normalized bucket")
	byStoredJob := map[string]crstatus.TestDetailsSummary{}
	for _, summary := range summaries {
		byStoredJob[summary.ProwJob] = summary
	}
	summary416, ok := byStoredJob["periodic-ci-4.16-e2e-aws"]
	require.True(t, ok, "4.16 job summary should retain its stored name")
	require.Len(t, summary416.JobRuns, 1)
	assert.Equal(t, 1, summary416.Stats.SuccessCount)
	summary417, ok := byStoredJob["periodic-ci-4.17-e2e-aws"]
	require.True(t, ok, "4.17 job summary should retain its stored name")
	require.Len(t, summary417.JobRuns, 1)
	assert.Equal(t, 1, summary417.Stats.FailureCount)
}

func TestTestExistsInBaseButNotSample(t *testing.T) {
	dbc := crTestDB(t)
	baseRelease := "4.16"
	sampleRelease := "4.17"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	baseJob := createProwJobWithVC(t, dbc, "periodic-e2e-aws-base-only", baseRelease, vc)
	sampleJob := createProwJobWithVC(t, dbc, "periodic-e2e-aws-sample-only", sampleRelease, vc)

	baseOnlyTest := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] base-only test")
	sampleOnlyTest := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] sample-only test")
	sharedTest := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] shared test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-missing")

	towBaseOnly := createTestOwnership(t, dbc, baseOnlyTest.ID, &suite.ID, "openshift-tests:base-only", "Storage", []string{"PVC"})
	towSampleOnly := createTestOwnership(t, dbc, sampleOnlyTest.ID, &suite.ID, "openshift-tests:sample-only", "Storage", []string{"PVC"})
	towShared := createTestOwnership(t, dbc, sharedTest.ID, &suite.ID, "openshift-tests:shared", "Storage", []string{"PVC"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// baseOnlyTest has base data but no sample data
	createCumulativeSummary(t, dbc, baseLookupStart, baseRelease, baseOnlyTest.ID, baseJob.ID, suite.ID, 80, 75, 3)
	createCumulativeSummary(t, dbc, baseLookupEnd, baseRelease, baseOnlyTest.ID, baseJob.ID, suite.ID, 100, 90, 5)

	// sampleOnlyTest has sample data but no base data
	createCumulativeSummary(t, dbc, sampleLookupStart, sampleRelease, sampleOnlyTest.ID, sampleJob.ID, suite.ID, 50, 40, 2)
	createCumulativeSummary(t, dbc, sampleLookupEnd, sampleRelease, sampleOnlyTest.ID, sampleJob.ID, suite.ID, 60, 48, 3)

	// sharedTest has data in both
	createCumulativeSummary(t, dbc, baseLookupStart, baseRelease, sharedTest.ID, baseJob.ID, suite.ID, 80, 75, 3)
	createCumulativeSummary(t, dbc, baseLookupEnd, baseRelease, sharedTest.ID, baseJob.ID, suite.ID, 100, 90, 5)
	createCumulativeSummary(t, dbc, sampleLookupStart, sampleRelease, sharedTest.ID, sampleJob.ID, suite.ID, 100, 90, 5)
	createCumulativeSummary(t, dbc, sampleLookupEnd, sampleRelease, sharedTest.ID, sampleJob.ID, suite.ID, 110, 98, 6)

	provider := postgres.NewPostgresProvider(dbc, nil)
	includeVariants := map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
	opts := reqopts.RequestOptions{
		ReleaseOptions: reqopts.ReleaseOptions{BaseRelease: reqopts.Release{
			Name:  baseRelease,
			Start: time.Date(2024, 5, 15, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
		}, SampleRelease: reqopts.Release{
			Name:  sampleRelease,
			Start: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC),
		}},
		AnalysisOptions: reqopts.AnalysisOptions{VariantOption: reqopts.Variants{
			DBGroupBy:       sets.New[string]("Platform", "Network"),
			ColumnGroupBy:   sets.New[string]("Platform"),
			IncludeVariants: includeVariants,
		}, AdvancedOption: reqopts.Advanced{MinimumFailure: 1}},
	}

	variantMap := map[string]string{"Platform": "aws", "Network": "ovn"}

	baseResult, errs := provider.QueryBaseTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	opts.VariantOption.IncludeVariants = includeVariants
	_, sampleResult, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	// baseOnlyTest: should be in base results, absent from sample
	baseOnlyKey := crtest.KeyWithVariants{TestID: towBaseOnly.UniqueID, Variants: variantMap}.Encode()
	_, inBase := baseResult[baseOnlyKey]
	assert.True(t, inBase, "base-only test should appear in base results")
	nonPlaceholderSample := filterPlaceholders(sampleResult)
	for _, ts := range nonPlaceholderSample {
		assert.NotEqual(t, towBaseOnly.UniqueID, ts.TestID,
			"base-only test should not appear in sample results")
	}

	// sampleOnlyTest: should be in sample results, absent from base
	sampleOnlyKey := crtest.KeyWithVariants{TestID: towSampleOnly.UniqueID, Variants: variantMap}.Encode()
	_, inSample := sampleResult[sampleOnlyKey]
	assert.True(t, inSample, "sample-only test should appear in sample results")
	nonPlaceholderBase := filterPlaceholders(baseResult)
	for _, ts := range nonPlaceholderBase {
		assert.NotEqual(t, towSampleOnly.UniqueID, ts.TestID,
			"sample-only test should not appear in base results")
	}

	// sharedTest: should be in both
	sharedKey := crtest.KeyWithVariants{TestID: towShared.UniqueID, Variants: variantMap}.Encode()
	_, inBase = baseResult[sharedKey]
	_, inSample = sampleResult[sharedKey]
	assert.True(t, inBase, "shared test should appear in base results")
	assert.True(t, inSample, "shared test should appear in sample results")
}

func TestSingleDayPeriod(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-1day", release, vc)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] single day test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-1day")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:1day-test", "Storage", []string{"PVC"})

	// Single-day range: [2024-06-10, 2024-06-11)
	// lookupStart = 2024-06-09, lookupEnd = 2024-06-10
	lookupStart := civil.Date{Year: 2024, Month: 6, Day: 9}
	lookupEnd := civil.Date{Year: 2024, Month: 6, Day: 10}

	// delta: runs=5, successes=2, flakes=1 → failures=2 (passes MinimumFailure=1)
	createCumulativeSummary(t, dbc, lookupStart, release, test.ID, job.ID, suite.ID, 100, 90, 5)
	createCumulativeSummary(t, dbc, lookupEnd, release, test.ID, job.ID, suite.ID, 105, 92, 6)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.SampleRelease.Start = time.Date(2024, 6, 10, 0, 0, 0, 0, time.UTC)
	opts.SampleRelease.End = time.Date(2024, 6, 11, 0, 0, 0, 0, time.UTC)

	opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
	_, result, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	key := crtest.KeyWithVariants{
		TestID:   tow.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}
	ts, ok := result[key.Encode()]
	require.True(t, ok, "single-day period should return results")
	assert.Equal(t, 5, ts.TotalCount, "delta for single day: 105-100=5")
	assert.Equal(t, 2, ts.SuccessCount, "delta for single day: 92-90=2")
	assert.Equal(t, 1, ts.FlakeCount, "delta for single day: 6-5=1")
}

func TestMinimumFailureWithCapabilityFilter(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-mfcap", release, vc)

	testHigh := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] high failure PVC test")
	testLow := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] low failure PVC test")
	testOther := intutil.CreateTest(t, dbc, "openshift-tests:[sig-network] high failure network test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-mfcap")

	// testHigh and testLow share PVC capability; testOther has Services capability
	createTestOwnership(t, dbc, testHigh.ID, &suite.ID, "openshift-tests:high-pvc", "Storage", []string{"PVC"})
	towLow := createTestOwnership(t, dbc, testLow.ID, &suite.ID, "openshift-tests:low-pvc", "Storage", []string{"PVC"})
	createTestOwnership(t, dbc, testOther.ID, &suite.ID, "openshift-tests:high-net", "Networking", []string{"Services"})

	startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
	endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

	// testHigh: runs=10, successes=5, flakes=0 -> failures=5
	createCumulativeSummary(t, dbc, startMinus1, release, testHigh.ID, job.ID, suite.ID, 100, 90, 5)
	createCumulativeSummary(t, dbc, endMinus1, release, testHigh.ID, job.ID, suite.ID, 110, 95, 5)

	// testLow: runs=10, successes=9, flakes=0 -> failures=1
	createCumulativeSummary(t, dbc, startMinus1, release, testLow.ID, job.ID, suite.ID, 50, 45, 2)
	createCumulativeSummary(t, dbc, endMinus1, release, testLow.ID, job.ID, suite.ID, 60, 54, 2)

	// testOther: runs=10, successes=5, flakes=0 -> failures=5 (but different capability)
	createCumulativeSummary(t, dbc, startMinus1, release, testOther.ID, job.ID, suite.ID, 200, 180, 10)
	createCumulativeSummary(t, dbc, endMinus1, release, testOther.ID, job.ID, suite.ID, 210, 185, 10)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.AdvancedOption.MinimumFailure = 3
	opts.TestIDOptions = []reqopts.TestIdentification{{
		Capability: "PVC",
	}}

	opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
	_, result, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	nonPlaceholders := filterPlaceholders(result)
	// testHigh has PVC capability and 5 failures >= 3: should appear
	// testLow has PVC capability, 1 failure < 3, and no base-side data at all: it's a one-sided
	// test, so belowThresholdRescueBranch surfaces it (PG/BQ parity fix) despite being below
	// MinimumFailure
	// testOther has 5 failures >= 3 but Services capability, not PVC: should NOT appear
	var sawLow bool
	for _, ts := range nonPlaceholders {
		if ts.TestID == towLow.UniqueID {
			sawLow = true
		}
		assert.NotEqual(t, "openshift-tests:high-net", ts.TestID,
			"non-PVC test should not appear with PVC capability filter")
	}
	assert.True(t, sawLow, "low-failure PVC test with no base-side data should be rescued as a one-sided test")
}

func TestDrillDownBySecondaryCapability(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-cap2", release, vc)

	// testShared has both PVC and IPv4 capabilities
	testShared := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] shared cap test")
	// testIPv4Only has only IPv4
	testIPv4Only := intutil.CreateTest(t, dbc, "openshift-tests:[sig-network] ipv4 only test")
	// testPVCOnly has only PVC
	testPVCOnly := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] pvc only test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-cap2")

	createTestOwnership(t, dbc, testShared.ID, &suite.ID, "openshift-tests:shared-cap", "Storage", []string{"PVC", "IPv4"})
	createTestOwnership(t, dbc, testIPv4Only.ID, &suite.ID, "openshift-tests:ipv4-only", "Networking", []string{"IPv4"})
	createTestOwnership(t, dbc, testPVCOnly.ID, &suite.ID, "openshift-tests:pvc-only", "Storage", []string{"PVC"})

	startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
	endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

	for _, testModel := range []models.Test{testShared, testIPv4Only, testPVCOnly} {
		createCumulativeSummary(t, dbc, startMinus1, release, testModel.ID, job.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, endMinus1, release, testModel.ID, job.ID, suite.ID, 110, 98, 6)
	}

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.TestIDOptions = []reqopts.TestIdentification{{
		Capability: "IPv4",
	}}

	opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
	_, result, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	nonPlaceholders := filterPlaceholders(result)
	for _, ts := range nonPlaceholders {
		assert.Contains(t, ts.Capabilities, "IPv4",
			"only tests with IPv4 capability should appear, got %v for %s", ts.Capabilities, ts.TestID)
	}

	// testPVCOnly should not appear (no IPv4 capability)
	for _, ts := range nonPlaceholders {
		assert.NotEqual(t, "openshift-tests:pvc-only", ts.TestID,
			"test with only PVC capability should not appear in IPv4 drill-down")
	}
}

func TestCapabilitiesArrayOverlapFilter(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-capoverlap", release, vc)

	testPVC := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] PVC overlap test")
	testIPv4 := intutil.CreateTest(t, dbc, "openshift-tests:[sig-network] IPv4 overlap test")
	testRBAC := intutil.CreateTest(t, dbc, "openshift-tests:[sig-auth] RBAC overlap test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-capoverlap")

	createTestOwnership(t, dbc, testPVC.ID, &suite.ID, "openshift-tests:pvc-overlap", "Storage", []string{"PVC", "IPv4"})
	createTestOwnership(t, dbc, testIPv4.ID, &suite.ID, "openshift-tests:ipv4-overlap", "Networking", []string{"IPv4", "Services"})
	createTestOwnership(t, dbc, testRBAC.ID, &suite.ID, "openshift-tests:rbac-overlap", "Authentication", []string{"RBAC"})

	startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
	endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

	for _, testModel := range []models.Test{testPVC, testIPv4, testRBAC} {
		createCumulativeSummary(t, dbc, startMinus1, release, testModel.ID, job.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, endMinus1, release, testModel.ID, job.ID, suite.ID, 110, 98, 6)
	}

	provider := postgres.NewPostgresProvider(dbc, nil)

	t.Run("single capability matches tests that contain it", func(t *testing.T) {
		opts := defaultReqOptions(release)
		opts.Capabilities = []string{"IPv4"}
		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		nonPlaceholders := filterPlaceholders(result)
		for _, ts := range nonPlaceholders {
			assert.Contains(t, ts.Capabilities, "IPv4",
				"only tests with IPv4 capability should appear, got %v for %s", ts.Capabilities, ts.TestID)
		}
		foundPVC := false
		foundIPv4 := false
		for _, ts := range nonPlaceholders {
			switch ts.TestID {
			case "openshift-tests:pvc-overlap":
				foundPVC = true
			case "openshift-tests:ipv4-overlap":
				foundIPv4 = true
			case "openshift-tests:rbac-overlap":
				t.Error("RBAC-only test should not appear with IPv4 filter")
			}
		}
		assert.True(t, foundPVC, "PVC test has IPv4 in its capabilities and should appear")
		assert.True(t, foundIPv4, "IPv4 test should appear")
	})

	t.Run("multiple capabilities match tests overlapping any", func(t *testing.T) {
		opts := defaultReqOptions(release)
		opts.Capabilities = []string{"PVC", "RBAC"}
		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		nonPlaceholders := filterPlaceholders(result)
		foundPVC := false
		foundRBAC := false
		for _, ts := range nonPlaceholders {
			switch ts.TestID {
			case "openshift-tests:pvc-overlap":
				foundPVC = true
			case "openshift-tests:rbac-overlap":
				foundRBAC = true
			case "openshift-tests:ipv4-overlap":
				t.Error("IPv4-only test (no PVC or RBAC) should not appear")
			}
		}
		assert.True(t, foundPVC, "PVC test should appear (overlaps PVC)")
		assert.True(t, foundRBAC, "RBAC test should appear (overlaps RBAC)")
	})

	t.Run("non-matching capability returns no non-placeholder results", func(t *testing.T) {
		opts := defaultReqOptions(release)
		opts.Capabilities = []string{"Nonexistent"}
		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		nonPlaceholders := filterPlaceholders(result)
		assert.Empty(t, nonPlaceholders, "no tests should match a nonexistent capability")
	})
}

func TestIgnoreDisruptionFilter(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-disruption", release, vc)

	testDisruption := intutil.CreateTest(t, dbc, "openshift-tests:[sig-disruption] disruption test")
	testStorage := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] PVC disruption test")
	testRBAC := intutil.CreateTest(t, dbc, "openshift-tests:[sig-auth] RBAC disruption test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-disruption")

	createTestOwnership(t, dbc, testDisruption.ID, &suite.ID, "openshift-tests:disruption-only", "Disruption", []string{"Disruption"})
	createTestOwnership(t, dbc, testStorage.ID, &suite.ID, "openshift-tests:storage-disruption", "Storage", []string{"PVC", "Disruption"})
	createTestOwnership(t, dbc, testRBAC.ID, &suite.ID, "openshift-tests:rbac-nodisruption", "Authentication", []string{"RBAC"})

	startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
	endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

	for _, testModel := range []models.Test{testDisruption, testStorage, testRBAC} {
		createCumulativeSummary(t, dbc, startMinus1, release, testModel.ID, job.ID, suite.ID, 100, 90, 5)
		createCumulativeSummary(t, dbc, endMinus1, release, testModel.ID, job.ID, suite.ID, 110, 98, 6)
	}

	provider := postgres.NewPostgresProvider(dbc, nil)

	t.Run("IgnoreDisruption excludes tests with Disruption capability", func(t *testing.T) {
		opts := defaultReqOptions(release)
		opts.AdvancedOption.IgnoreDisruption = true
		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		nonPlaceholders := filterPlaceholders(result)
		for _, ts := range nonPlaceholders {
			assert.NotContains(t, ts.Capabilities, "Disruption",
				"tests with Disruption capability should be excluded, got %v for %s", ts.Capabilities, ts.TestID)
		}
		foundRBAC := false
		for _, ts := range nonPlaceholders {
			switch ts.TestID {
			case "openshift-tests:disruption-only":
				t.Error("disruption-only test should not appear with IgnoreDisruption=true")
			case "openshift-tests:storage-disruption":
				t.Error("test with Disruption in capabilities should not appear with IgnoreDisruption=true")
			case "openshift-tests:rbac-nodisruption":
				foundRBAC = true
			}
		}
		assert.True(t, foundRBAC, "RBAC test without Disruption capability should appear")
	})

	t.Run("IgnoreDisruption false includes all tests", func(t *testing.T) {
		opts := defaultReqOptions(release)
		opts.AdvancedOption.IgnoreDisruption = false
		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		nonPlaceholders := filterPlaceholders(result)
		foundDisruption := false
		foundStorage := false
		foundRBAC := false
		for _, ts := range nonPlaceholders {
			switch ts.TestID {
			case "openshift-tests:disruption-only":
				foundDisruption = true
			case "openshift-tests:storage-disruption":
				foundStorage = true
			case "openshift-tests:rbac-nodisruption":
				foundRBAC = true
			}
		}
		assert.True(t, foundDisruption, "disruption-only test should appear with IgnoreDisruption=false")
		assert.True(t, foundStorage, "storage-disruption test should appear with IgnoreDisruption=false")
		assert.True(t, foundRBAC, "RBAC test should appear with IgnoreDisruption=false")
	})

	t.Run("IgnoreDisruption combined with capabilities filter", func(t *testing.T) {
		opts := defaultReqOptions(release)
		opts.AdvancedOption.IgnoreDisruption = true
		opts.Capabilities = []string{"PVC"}
		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)

		nonPlaceholders := filterPlaceholders(result)
		assert.Empty(t, nonPlaceholders,
			"storage-disruption has PVC but also Disruption, so it should be excluded; no tests should remain")
	})
}

func TestMixedLifecycleRowsProduceCorrectCounts(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-lifecycle", release, vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] PVC lifecycle test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:lifecycle", "Storage", []string{"PersistentVolumes"})

	startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
	endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

	// Blocking: runs=10, successes=8, flakes=1
	createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job.ID, suite.ID, 100, 90, 5, withLifecycle("blocking"))
	createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job.ID, suite.ID, 110, 98, 6, withLifecycle("blocking"))

	// Informing: runs=20, successes=15, flakes=2
	createCumulativeSummary(t, dbc, startMinus1, release, test.ID, job.ID, suite.ID, 50, 40, 3, withLifecycle("informing"))
	createCumulativeSummary(t, dbc, endMinus1, release, test.ID, job.ID, suite.ID, 70, 55, 5, withLifecycle("informing"))

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	includeVariants := map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	opts.VariantOption.IncludeVariants = includeVariants
	_, result, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)
	require.NotEmpty(t, result)

	key := crtest.KeyWithVariants{
		TestID:   tow.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}
	ts, ok := result[key.Encode()]
	require.True(t, ok, "expected key %s in results", key.Encode())

	// Correct: blocking (10) + informing (20) = 30 runs
	// Without lifecycle join fix, cross-product would inflate to 40
	assert.Equal(t, 30, ts.TotalCount)
	assert.Equal(t, 23, ts.SuccessCount) // blocking 8 + informing 15
	assert.Equal(t, 3, ts.FlakeCount)    // blocking 1 + informing 2
}

func TestLifecycleFilterExcludesInformingFromSample(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-lifecycle-filter", release, vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-network] informing filter test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:lifecycle-filter", "Networking", []string{"Connectivity"})

	// defaultReqOptions uses:
	//   sample: 2024-06-01 to 2024-06-15 -> lookup dates: 2024-05-31 (start-1), 2024-06-14 (end-1)
	//   base:   2024-05-15 to 2024-06-01 -> lookup dates: 2024-05-14 (start-1), 2024-06-01 (end+1-1)
	// Create prefix-sum rows at all four lookup dates.
	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// Blocking: base period adds 5 runs (3 success, 1 flake), sample period adds 10 runs (8 success, 1 flake)
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 80, 70, 4, withLifecycle("blocking"))
	createCumulativeSummary(t, dbc, sampleLookupStart, release, test.ID, job.ID, suite.ID, 85, 73, 5, withLifecycle("blocking"))
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 85, 73, 5, withLifecycle("blocking"))
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, test.ID, job.ID, suite.ID, 95, 81, 6, withLifecycle("blocking"))

	// Informing: base period adds 8 runs (6 success, 1 flake), sample period adds 20 runs (15 success, 2 flakes)
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 30, 24, 2, withLifecycle("informing"))
	createCumulativeSummary(t, dbc, sampleLookupStart, release, test.ID, job.ID, suite.ID, 38, 30, 3, withLifecycle("informing"))
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 38, 30, 3, withLifecycle("informing"))
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, test.ID, job.ID, suite.ID, 58, 45, 5, withLifecycle("informing"))

	provider := postgres.NewPostgresProvider(dbc, nil)
	includeVariants := map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	key := crtest.KeyWithVariants{
		TestID:   tow.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}

	t.Run("sample with lifecycle=blocking excludes informing", func(t *testing.T) {
		opts := defaultReqOptions(release)
		opts.Lifecycles = []string{"blocking"}

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)
		require.NotEmpty(t, result)

		ts, ok := result[key.Encode()]
		require.True(t, ok, "expected key %s in results", key.Encode())

		// Only blocking sample counts: 10 runs, 8 successes, 1 flake
		assert.Equal(t, 10, ts.TotalCount)
		assert.Equal(t, 8, ts.SuccessCount)
		assert.Equal(t, 1, ts.FlakeCount)
	})

	t.Run("base query does not filter by lifecycle", func(t *testing.T) {
		opts := defaultReqOptions(release)
		opts.Lifecycles = []string{"blocking"}

		result, errs := provider.QueryBaseTestStatus(context.Background(), opts)
		require.Empty(t, errs)
		require.NotEmpty(t, result)

		ts, ok := result[key.Encode()]
		require.True(t, ok, "expected key %s in results", key.Encode())

		// Base includes both blocking (5 runs) and informing (8 runs) = 13 runs
		assert.Equal(t, 13, ts.TotalCount)
		assert.Equal(t, 9, ts.SuccessCount) // blocking 3 + informing 6
		assert.Equal(t, 2, ts.FlakeCount)   // blocking 1 + informing 1
	})

	t.Run("sample without lifecycle filter includes all", func(t *testing.T) {
		opts := defaultReqOptions(release)

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)
		require.NotEmpty(t, result)

		ts, ok := result[key.Encode()]
		require.True(t, ok, "expected key %s in results", key.Encode())

		// Both blocking (10) + informing (20) = 30 runs
		assert.Equal(t, 30, ts.TotalCount)
		assert.Equal(t, 23, ts.SuccessCount) // blocking 8 + informing 15
		assert.Equal(t, 3, ts.FlakeCount)    // blocking 1 + informing 2
	})

	t.Run("sample with lifecycle=informing returns only informing", func(t *testing.T) {
		opts := defaultReqOptions(release)
		opts.Lifecycles = []string{"informing"}

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)
		require.NotEmpty(t, result)

		ts, ok := result[key.Encode()]
		require.True(t, ok, "expected key %s in results", key.Encode())

		// Only informing sample counts: 20 runs, 15 successes, 2 flakes
		assert.Equal(t, 20, ts.TotalCount)
		assert.Equal(t, 15, ts.SuccessCount)
		assert.Equal(t, 2, ts.FlakeCount)
	})

	t.Run("sample with both lifecycles returns all", func(t *testing.T) {
		opts := defaultReqOptions(release)
		opts.Lifecycles = []string{"blocking", "informing"}

		opts.VariantOption.IncludeVariants = includeVariants
		_, result, errs := provider.QueryTestStatus(context.Background(), opts)
		require.Empty(t, errs)
		require.NotEmpty(t, result)

		ts, ok := result[key.Encode()]
		require.True(t, ok, "expected key %s in results", key.Encode())

		// Both blocking (10) + informing (20) = 30 runs
		assert.Equal(t, 30, ts.TotalCount)
		assert.Equal(t, 23, ts.SuccessCount)
		assert.Equal(t, 3, ts.FlakeCount)
	})
}

func TestInformingOnlyTestExcludedFromSamplePlaceholders(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-placeholder-lifecycle", release, vc)

	testBoth := intutil.CreateTest(t, dbc, "openshift-tests:[sig-network] test with both lifecycles")
	testInformingOnly := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] informing-only test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests")

	towBoth := createTestOwnership(t, dbc, testBoth.ID, &suite.ID, "openshift-tests:both-lifecycle", "Networking", []string{"Connectivity"})
	createTestOwnership(t, dbc, testInformingOnly.ID, &suite.ID, "openshift-tests:informing-only", "Storage", []string{"PVC"})

	startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
	endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

	// testBoth: blocking data in sample period (10 runs, 8 successes, 1 flake)
	createCumulativeSummary(t, dbc, startMinus1, release, testBoth.ID, job.ID, suite.ID, 80, 70, 4, withLifecycle("blocking"))
	createCumulativeSummary(t, dbc, endMinus1, release, testBoth.ID, job.ID, suite.ID, 90, 78, 5, withLifecycle("blocking"))
	// testBoth: informing data
	createCumulativeSummary(t, dbc, startMinus1, release, testBoth.ID, job.ID, suite.ID, 30, 24, 2, withLifecycle("informing"))
	createCumulativeSummary(t, dbc, endMinus1, release, testBoth.ID, job.ID, suite.ID, 50, 39, 4, withLifecycle("informing"))

	// testInformingOnly: ONLY informing data in sample period (20 runs)
	createCumulativeSummary(t, dbc, startMinus1, release, testInformingOnly.ID, job.ID, suite.ID, 30, 24, 2, withLifecycle("informing"))
	createCumulativeSummary(t, dbc, endMinus1, release, testInformingOnly.ID, job.ID, suite.ID, 50, 39, 4, withLifecycle("informing"))

	provider := postgres.NewPostgresProvider(dbc, nil)
	includeVariants := map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	opts := defaultReqOptions(release)
	opts.Lifecycles = []string{"blocking"}

	opts.VariantOption.IncludeVariants = includeVariants
	_, result, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	keyBoth := crtest.KeyWithVariants{
		TestID:   towBoth.UniqueID,
		Variants: map[string]string{"Platform": "aws", "Network": "ovn"},
	}
	ts, ok := result[keyBoth.Encode()]
	require.True(t, ok, "test with blocking data should be present")
	assert.Equal(t, 10, ts.TotalCount)
	assert.Equal(t, 8, ts.SuccessCount)
	assert.Equal(t, 1, ts.FlakeCount)

	// testInformingOnly should be absent entirely, including placeholders.
	// With lifecycle=blocking, this test has no data, so its component (Storage)
	// should not appear in the grid.
	for encodedKey, ts := range result {
		if ts.Component == "Storage" {
			t.Errorf("informing-only test's component should not appear in results, found key %s with component Storage", encodedKey)
		}
	}
}

func TestCrossCompareWithLifecycleFilter(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vcHA := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:ha"})
	vcSingle := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:single"})

	jobHA := createProwJobWithVC(t, dbc, "periodic-e2e-aws-ha-lifecycle", release, vcHA)
	jobSingle := createProwJobWithVC(t, dbc, "periodic-e2e-aws-single-lifecycle", release, vcSingle)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] cross-compare lifecycle test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-ccl")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:cc-lifecycle", "Storage", []string{"PVC"})

	startMinus1 := civil.Date{Year: 2024, Month: 5, Day: 31}
	endMinus1 := civil.Date{Year: 2024, Month: 6, Day: 14}

	// HA job: blocking 10 runs, informing 5 runs in sample period
	createCumulativeSummary(t, dbc, startMinus1, release, test.ID, jobHA.ID, suite.ID, 100, 90, 5, withLifecycle("blocking"))
	createCumulativeSummary(t, dbc, endMinus1, release, test.ID, jobHA.ID, suite.ID, 110, 98, 6, withLifecycle("blocking"))
	createCumulativeSummary(t, dbc, startMinus1, release, test.ID, jobHA.ID, suite.ID, 40, 35, 2, withLifecycle("informing"))
	createCumulativeSummary(t, dbc, endMinus1, release, test.ID, jobHA.ID, suite.ID, 45, 39, 3, withLifecycle("informing"))

	// Single job: blocking 20 runs (15 successes, 2 flakes), informing 8 runs in sample period
	createCumulativeSummary(t, dbc, startMinus1, release, test.ID, jobSingle.ID, suite.ID, 50, 40, 3, withLifecycle("blocking"))
	createCumulativeSummary(t, dbc, endMinus1, release, test.ID, jobSingle.ID, suite.ID, 70, 55, 5, withLifecycle("blocking"))
	createCumulativeSummary(t, dbc, startMinus1, release, test.ID, jobSingle.ID, suite.ID, 20, 18, 1, withLifecycle("informing"))
	createCumulativeSummary(t, dbc, endMinus1, release, test.ID, jobSingle.ID, suite.ID, 28, 25, 2, withLifecycle("informing"))

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.Lifecycles = []string{"blocking"}
	opts.VariantOption.DBGroupBy = sets.New[string]("Platform", "Topology")
	opts.VariantOption.ColumnGroupBy = sets.New[string]("Platform")
	opts.VariantOption.VariantCrossCompare = []string{"Topology"}
	opts.VariantOption.CompareVariants = map[string][]string{"Topology": {"single"}}

	includeVariants := map[string][]string{
		"Platform": {"aws"},
		"Topology": {"ha"},
	}

	opts.VariantOption.IncludeVariants = includeVariants
	_, result, errs := provider.QueryTestStatus(context.Background(), opts)
	require.Empty(t, errs)

	nonPlaceholders := filterPlaceholders(result)
	require.NotEmpty(t, nonPlaceholders, "should return results for cross-compare with lifecycle filter")
	for _, ts := range nonPlaceholders {
		assert.Equal(t, "single", ts.Variants["Topology"],
			"should return sample-side (single) data, not base-side (ha)")
		// Only blocking counts from the single job: 20 runs, 15 successes, 2 flakes
		assert.Equal(t, 20, ts.TotalCount)
		assert.Equal(t, 15, ts.SuccessCount)
		assert.Equal(t, 2, ts.FlakeCount)
	}
}

// --- Test Details Report Tests ---

func testDetailsReqOptions(testID string, variants map[string]string) reqopts.RequestOptions {
	opts := defaultReqOptions("4.16")
	opts.TestIDOptions = []reqopts.TestIdentification{{
		TestID:            testID,
		RequestedVariants: variants,
	}}
	opts.VariantOption.IncludeVariants = map[string][]string{}
	for k, v := range variants {
		opts.VariantOption.IncludeVariants[k] = []string{v}
	}
	return opts
}

func TestGenerateTestDetailsReportMultiTest_MultipleVariantsForSameTestID(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vcAWSAMD64 := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn", "Architecture:amd64"})
	vcAWSARM64 := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn", "Architecture:arm64"})
	vcGCPAMD64 := createVariantCombination(t, dbc, []string{"Platform:gcp", "Network:ovn", "Architecture:amd64"})
	jobAWSAMD64 := createProwJobWithVC(t, dbc, "periodic-cache-primer-aws-ovn-amd64", release, vcAWSAMD64)
	jobAWSARM64 := createProwJobWithVC(t, dbc, "periodic-cache-primer-aws-ovn-arm64", release, vcAWSARM64)
	jobGCPAMD64 := createProwJobWithVC(t, dbc, "periodic-cache-primer-gcp-ovn-amd64", release, vcGCPAMD64)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] shared cache primer test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-cache-primer")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:cache-primer-shared", "Storage", []string{"PVC"})

	baseStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	for _, job := range []models.ProwJob{jobAWSAMD64, jobAWSARM64, jobGCPAMD64} {
		createCumulativeSummary(t, dbc, baseStart, release, test.ID, job.ID, suite.ID, 0, 0, 0)
		createCumulativeSummary(t, dbc, baseEnd, release, test.ID, job.ID, suite.ID, 100, 100, 0)
	}

	requested := []struct {
		variants   map[string]string
		job        models.ProwJob
		sampleRuns int
	}{
		{variants: map[string]string{"Platform": "aws", "Network": "ovn", "Architecture": "amd64"}, job: jobAWSAMD64, sampleRuns: 10},
		{variants: map[string]string{"Platform": "aws", "Network": "ovn", "Architecture": "arm64"}, job: jobAWSARM64, sampleRuns: 6},
		{variants: map[string]string{"Platform": "gcp", "Network": "ovn", "Architecture": "amd64"}, job: jobGCPAMD64, sampleRuns: 8},
	}
	for _, tc := range requested {
		for i := range tc.sampleRuns {
			timestamp := time.Date(2024, 6, 2+i, 12, 0, 0, 0, time.UTC)
			run := createProwJobRunForCR(t, dbc, tc.job.ID, release, timestamp)
			createProwJobRunTest(t, dbc, run.ID, tc.job.ID, test.ID, &suite.ID, 12, release, timestamp)
		}
	}

	opts := defaultReqOptions(release)
	opts.TestIDOptions = []reqopts.TestIdentification{
		{TestID: tow.UniqueID, RequestedVariants: requested[0].variants},
		{TestID: tow.UniqueID, RequestedVariants: requested[1].variants},
		{TestID: tow.UniqueID, RequestedVariants: requested[2].variants},
	}
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws", "gcp"},
		"Network":  {"ovn"},
	}

	provider := postgres.NewPostgresProvider(dbc, nil)
	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	reports, errs := generator.GenerateTestDetailsReportMultiTest(ctx)
	require.Empty(t, errs)
	require.Len(t, reports, len(requested))
	for i, tc := range requested {
		report := reports[i]
		assert.Equal(t, tow.UniqueID, report.TestID)
		assert.Equal(t, tc.variants, report.Variants)
		require.Len(t, report.Analyses, 1)
		analysis := report.Analyses[0]
		require.NotNil(t, analysis.BaseStats)
		assert.Equal(t, 100, analysis.BaseStats.Total())
		assert.Equal(t, 100, analysis.BaseStats.SuccessCount)
		assert.Equal(t, tc.sampleRuns, analysis.SampleStats.Total())
		assert.Equal(t, 0, analysis.SampleStats.SuccessCount)
		require.Len(t, analysis.JobStats, 1)
		assert.Equal(t, tc.job.Name, analysis.JobStats[0].SampleJobName)
		assert.Len(t, analysis.JobStats[0].SampleJobRunStats, tc.sampleRuns)
	}
}

func TestQueryBaseJobRunTestStatus_GASnapshotCountsWithPartialRawRuns(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.15"
	gaDate := civil.Date{Year: 2024, Month: 3, Day: 1}
	createReleaseDefinition(t, dbc, release, &gaDate)
	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job1 := createProwJobWithVC(t, dbc, "periodic-ga-f1-aws", release, vc)
	job2 := createProwJobWithVC(t, dbc, "periodic-ga-f2-aws", release, vc)
	rawOnlyJob := createProwJobWithVC(t, dbc, "periodic-ga-raw-only", release, vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] partial GA raw rows")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-ga-partial")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:ga-partial", "Storage", []string{"PVC"})
	createGARawData(t, dbc, release, 30, test.ID, job1.ID, suite.ID, 50, 45, 2)
	createGARawData(t, dbc, release, 30, test.ID, job2.ID, suite.ID, 10, 8, 1)
	var retainedRunIDs []string
	var rawOnlyRunID string
	for i, job := range []models.ProwJob{job1, job2, rawOnlyJob} {
		timestamp := gaDate.AddDays(-10 + i).In(time.UTC)
		run := createProwJobRunForCR(t, dbc, job.ID, release, timestamp)
		createProwJobRunTest(t, dbc, run.ID, job.ID, test.ID, &suite.ID, 12, release, timestamp)
		if i < 2 {
			retainedRunIDs = append(retainedRunIDs, strconv.FormatUint(uint64(run.ID), 10))
		} else {
			rawOnlyRunID = strconv.FormatUint(uint64(run.ID), 10)
		}
	}

	opts := defaultReqOptions(release)
	opts.BaseRelease = reqopts.Release{Name: release, Start: gaDate.AddDays(-30).In(time.UTC), End: gaDate.In(time.UTC)}
	opts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID, RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"}}}
	opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
	provider := postgres.NewPostgresProvider(dbc, nil)
	result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
	require.Empty(t, errs)
	require.Len(t, result, 2)
	rawOnlySummaries := result[utils.NormalizeProwJobName(rawOnlyJob.Name)]
	require.Len(t, rawOnlySummaries, 1)
	assert.Equal(t, crtest.Stats{}, rawOnlySummaries[0].Stats, "raw-only jobs must not add GA statistics")
	require.Len(t, rawOnlySummaries[0].JobRuns, 1)
	assert.Equal(t, rawOnlyRunID, rawOnlySummaries[0].JobRuns[0].ProwJobRunID)
	summaries := result[utils.NormalizeProwJobName(job1.Name)]
	var stats crtest.Stats
	var runs []crstatus.JobRunDetail
	for _, summary := range summaries {
		stats = stats.Add(summary.Stats, false)
		runs = append(runs, summary.JobRuns...)
	}
	assert.Equal(t, 53, stats.SuccessCount)
	assert.Equal(t, 4, stats.FailureCount)
	assert.Equal(t, 3, stats.FlakeCount)
	var runIDs []string
	for _, run := range runs {
		runIDs = append(runIDs, run.ProwJobRunID)
	}
	assert.ElementsMatch(t, retainedRunIDs, runIDs, "raw runs for colliding normalized jobs must appear exactly once")

	sampleTime := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	sampleRun := createProwJobRunForCR(t, dbc, job1.ID, release, sampleTime)
	createProwJobRunTest(t, dbc, sampleRun.ID, job1.ID, test.ID, &suite.ID, 12, release, sampleTime)
	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	reports, errs := generator.GenerateTestDetailsReportMultiTest(context.Background())
	require.Empty(t, errs)
	require.Len(t, reports, 1)
	require.Len(t, reports[0].Analyses, 1)
	require.Len(t, reports[0].Analyses[0].JobStats, 3)
	assert.Equal(t, stats, reports[0].Analyses[0].BaseStats.Stats)
	jobStatsByBaseJob := make(map[string]int, len(reports[0].Analyses[0].JobStats))
	for _, jobStats := range reports[0].Analyses[0].JobStats {
		jobStatsByBaseJob[jobStats.BaseJobName] = len(jobStatsByBaseJob)
	}
	require.Contains(t, jobStatsByBaseJob, job1.Name)
	require.Contains(t, jobStatsByBaseJob, job2.Name)
	require.Contains(t, jobStatsByBaseJob, rawOnlyJob.Name)
	job1Stats := reports[0].Analyses[0].JobStats[jobStatsByBaseJob[job1.Name]]
	assert.Len(t, job1Stats.BaseJobRunStats, 1)
	assert.Len(t, job1Stats.SampleJobRunStats, 1)
	job2Stats := reports[0].Analyses[0].JobStats[jobStatsByBaseJob[job2.Name]]
	assert.Len(t, job2Stats.BaseJobRunStats, 1)
	assert.Empty(t, job2Stats.SampleJobRunStats)
	rawOnlyStats := reports[0].Analyses[0].JobStats[jobStatsByBaseJob[rawOnlyJob.Name]]
	assert.Len(t, rawOnlyStats.BaseJobRunStats, 1)
	assert.Empty(t, rawOnlyStats.SampleJobRunStats)

	opts.SkipGABaseJobRuns = true
	statsOnly, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
	require.Empty(t, errs)
	var statsWithoutRuns crtest.Stats
	for _, summary := range statsOnly[utils.NormalizeProwJobName(job1.Name)] {
		statsWithoutRuns = statsWithoutRuns.Add(summary.Stats, false)
		assert.Empty(t, summary.JobRuns)
	}
	assert.Equal(t, stats, statsWithoutRuns)

	generator = componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	reports, errs = generator.GenerateTestDetailsReportMultiTest(context.Background())
	require.Empty(t, errs)
	require.Len(t, reports, 1)
	require.Len(t, reports[0].Analyses, 1)
	require.Len(t, reports[0].Analyses[0].JobStats, 2)
	assert.Equal(t, stats, reports[0].Analyses[0].BaseStats.Stats)
	jobStatsByBaseJob = make(map[string]int, len(reports[0].Analyses[0].JobStats))
	for _, jobStats := range reports[0].Analyses[0].JobStats {
		jobStatsByBaseJob[jobStats.BaseJobName] = len(jobStatsByBaseJob)
	}
	require.Contains(t, jobStatsByBaseJob, job1.Name)
	require.Contains(t, jobStatsByBaseJob, job2.Name)
	job1Stats = reports[0].Analyses[0].JobStats[jobStatsByBaseJob[job1.Name]]
	assert.Empty(t, job1Stats.BaseJobRunStats)
	assert.Len(t, job1Stats.SampleJobRunStats, 1)
	job2Stats = reports[0].Analyses[0].JobStats[jobStatsByBaseJob[job2.Name]]
	assert.Empty(t, job2Stats.BaseJobRunStats)
	assert.Empty(t, job2Stats.SampleJobRunStats)

	// The stats-only path must not query the raw table at all.
	require.NoError(t, dbc.DB.Exec("ALTER TABLE prow_job_run_tests RENAME TO unavailable_run_tests").Error)
	statsOnly, errs = provider.QueryBaseJobRunTestStatus(context.Background(), opts)
	require.Empty(t, errs)
	require.NotEmpty(t, statsOnly)
}

// TestQueryBaseJobRunTestStatus_GARawOnlyNormalizedJob keeps retained f24 and
// f48 runs under their stored jobs when they share a normalized name and test key.
func TestQueryBaseJobRunTestStatus_GARawOnlyNormalizedJob(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.15"
	gaDate := civil.Date{Year: 2024, Month: 3, Day: 1}
	createReleaseDefinition(t, dbc, release, &gaDate)
	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	snapshotJob := createProwJobWithVC(t, dbc, "periodic-ga-frequency-f24-aws", release, vc)
	rawOnlyJob := createProwJobWithVC(t, dbc, "periodic-ga-frequency-f48-aws", release, vc)
	require.Equal(t, utils.NormalizeProwJobName(snapshotJob.Name), utils.NormalizeProwJobName(rawOnlyJob.Name))
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] normalized raw-only GA job")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-ga-normalized-raw-only")
	ownership := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:ga-normalized-raw-only", "Storage", []string{"PVC"})
	createGARawData(t, dbc, release, 30, test.ID, snapshotJob.ID, suite.ID, 5, 4, 0)

	rawRunAt := gaDate.AddDays(-2).In(time.UTC)
	snapshotRun := createProwJobRunForCR(t, dbc, snapshotJob.ID, release, rawRunAt)
	createProwJobRunTest(t, dbc, snapshotRun.ID, snapshotJob.ID, test.ID, &suite.ID, 12, release, rawRunAt)
	rawRun := createProwJobRunForCR(t, dbc, rawOnlyJob.ID, release, rawRunAt)
	createProwJobRunTest(t, dbc, rawRun.ID, rawOnlyJob.ID, test.ID, &suite.ID, 12, release, rawRunAt)

	opts := defaultReqOptions(release)
	opts.BaseRelease = reqopts.Release{Name: release, Start: gaDate.AddDays(-30).In(time.UTC), End: gaDate.In(time.UTC)}
	opts.TestIDOptions = []reqopts.TestIdentification{{TestID: ownership.UniqueID, RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"}}}
	opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
	provider := postgres.NewPostgresProvider(dbc, nil)

	result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
	require.Empty(t, errs)
	summaries := result[utils.NormalizeProwJobName(snapshotJob.Name)]
	require.Len(t, summaries, 2)

	byJob := make(map[string]crstatus.TestDetailsSummary, len(summaries))
	for _, summary := range summaries {
		byJob[summary.ProwJob] = summary
	}
	snapshotSummary, ok := byJob[snapshotJob.Name]
	require.True(t, ok)
	assert.Equal(t, crtest.NewTestStats(4, 1, 0, false), snapshotSummary.Stats)
	require.Len(t, snapshotSummary.JobRuns, 1)
	assert.Equal(t, strconv.FormatUint(uint64(snapshotRun.ID), 10), snapshotSummary.JobRuns[0].ProwJobRunID)
	rawOnlySummary, ok := byJob[rawOnlyJob.Name]
	require.True(t, ok)
	assert.Equal(t, crtest.Stats{}, rawOnlySummary.Stats)
	require.Len(t, rawOnlySummary.JobRuns, 1)
	assert.Equal(t, strconv.FormatUint(uint64(rawRun.ID), 10), rawOnlySummary.JobRuns[0].ProwJobRunID)

	sampleRunAt := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	sampleRun := createProwJobRunForCR(t, dbc, snapshotJob.ID, release, sampleRunAt)
	createProwJobRunTest(t, dbc, sampleRun.ID, snapshotJob.ID, test.ID, &suite.ID, 12, release, sampleRunAt)
	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	reports, errs := generator.GenerateTestDetailsReportMultiTest(context.Background())
	require.Empty(t, errs)
	require.Len(t, reports, 1)
	require.Len(t, reports[0].Analyses, 1)
	require.Len(t, reports[0].Analyses[0].JobStats, 2)

	byBaseJobStats := make(map[string]int, len(reports[0].Analyses[0].JobStats))
	for i, jobStats := range reports[0].Analyses[0].JobStats {
		byBaseJobStats[jobStats.BaseJobName] = i
	}

	snapshotJobIndex, ok := byBaseJobStats[snapshotJob.Name]
	require.True(t, ok)
	snapshotJobStats := reports[0].Analyses[0].JobStats[snapshotJobIndex]
	assert.Equal(t, snapshotJob.Name, snapshotJobStats.SampleJobName)
	require.Len(t, snapshotJobStats.BaseJobRunStats, 1)
	assert.Equal(t, strconv.FormatUint(uint64(snapshotRun.ID), 10), snapshotJobStats.BaseJobRunStats[0].JobRunID)
	require.Len(t, snapshotJobStats.SampleJobRunStats, 1)
	assert.Equal(t, strconv.FormatUint(uint64(sampleRun.ID), 10), snapshotJobStats.SampleJobRunStats[0].JobRunID)

	rawOnlyJobIndex, ok := byBaseJobStats[rawOnlyJob.Name]
	require.True(t, ok)
	rawOnlyJobStats := reports[0].Analyses[0].JobStats[rawOnlyJobIndex]
	assert.Empty(t, rawOnlyJobStats.SampleJobName)
	require.Len(t, rawOnlyJobStats.BaseJobRunStats, 1)
	assert.Equal(t, strconv.FormatUint(uint64(rawRun.ID), 10), rawOnlyJobStats.BaseJobRunStats[0].JobRunID)
	assert.Empty(t, rawOnlyJobStats.SampleJobRunStats)
}

func TestQueryBaseJobRunTestStatus_MixedRawAndAggregateKeys(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"
	vcAWS := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	vcGCP := createVariantCombination(t, dbc, []string{"Platform:gcp", "Network:ovn"})
	jobAWS := createProwJobWithVC(t, dbc, "periodic-td-mixed-aws", release, vcAWS)
	jobGCP := createProwJobWithVC(t, dbc, "periodic-td-mixed-gcp", release, vcGCP)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] mixed base sources test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-td-mixed")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:td-mixed", "Storage", []string{"PVC"})

	for _, job := range []models.ProwJob{jobAWS, jobGCP} {
		createCumulativeSummary(t, dbc, civil.Date{Year: 2024, Month: 5, Day: 14}, release, test.ID, job.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, civil.Date{Year: 2024, Month: 6, Day: 1}, release, test.ID, job.ID, suite.ID, 100, 90, 5)
	}
	baseTimestamp := time.Date(2024, 5, 20, 12, 0, 0, 0, time.UTC)
	run := createProwJobRunForCR(t, dbc, jobAWS.ID, release, baseTimestamp)
	createProwJobRunTest(t, dbc, run.ID, jobAWS.ID, test.ID, &suite.ID, 1, release, baseTimestamp)

	opts := defaultReqOptions(release)
	opts.TestIDOptions = []reqopts.TestIdentification{
		{TestID: tow.UniqueID, RequestedVariants: map[string]string{"Platform": "aws", "Network": "ovn"}},
		{TestID: tow.UniqueID, RequestedVariants: map[string]string{"Platform": "gcp", "Network": "ovn"}},
	}
	opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws", "gcp"}, "Network": {"ovn"}}
	provider := postgres.NewPostgresProvider(dbc, nil)

	statuses, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)

	require.Empty(t, errs)
	require.Len(t, statuses, 2, "aggregate-only keys should be included alongside per-run keys")
	raw := statuses[utils.NormalizeProwJobName(jobAWS.Name)]
	require.Len(t, raw, 1)
	assert.Equal(t, 20, raw[0].Stats.Total(), "cumulative statistics are authoritative for keys that also have raw runs")
	assert.Equal(t, 15, raw[0].Stats.SuccessCount)
	assert.Equal(t, 2, raw[0].Stats.FlakeCount)
	assert.Len(t, raw[0].JobRuns, 1, "raw runs are attached to the cumulative summary")
	aggregate := statuses[utils.NormalizeProwJobName(jobGCP.Name)]
	require.Len(t, aggregate, 1)
	assert.Equal(t, 20, aggregate[0].Stats.Total())
	assert.Equal(t, 15, aggregate[0].Stats.SuccessCount)
	assert.Empty(t, aggregate[0].JobRuns)
}

// TestQueryBaseJobRunTestStatus_RawWithoutCumulativeSummaryFails pins the fail-closed merge.
// Retained raw runs are only attached to authoritative cumulative statistics, so a raw run with
// no matching cumulative summary means the two data sources disagree. The query must report the
// integrity error instead of silently returning partial results or raw-derived statistics.
func TestQueryBaseJobRunTestStatus_RawWithoutCumulativeSummaryFails(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-raw-no-cumulative-aws", release, vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] raw without cumulative test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-raw-no-cumulative")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:raw-no-cumulative", "Storage", []string{"PVC"})

	ts := time.Date(2024, 5, 20, 12, 0, 0, 0, time.UTC)
	run := createProwJobRunForCR(t, dbc, job.ID, release, ts)
	createProwJobRunTest(t, dbc, run.ID, job.ID, test.ID, &suite.ID, 1, release, ts)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID}}
	opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}

	result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
	require.NotEmpty(t, errs, "a non-GA base raw run without a cumulative summary is a data integrity error")
	assert.Nil(t, result, "the query must not return partial results when the data sources disagree")
	require.ErrorContains(t, errs[0], "raw detail has no cumulative summary")
	assert.ErrorContains(t, errs[0], "release="+release)
	assert.ErrorContains(t, errs[0], job.Name)
}

// TestQueryBaseJobRunTestStatus_GADateWithoutSnapshotUsesCumulativeSummary covers the boundary
// between the GA snapshot path and the cumulative merge: a release can have a GA date and a base
// window that exactly matches a GA lookback while no snapshot rows exist yet, for example after a
// skipped snapshot rebuild. The query must fall back to the cumulative prefix sum for statistics
// and still attach retained raw runs.
func TestQueryBaseJobRunTestStatus_GADateWithoutSnapshotUsesCumulativeSummary(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.15"
	gaDate := civil.Date{Year: 2024, Month: 3, Day: 1}
	createReleaseDefinition(t, dbc, release, &gaDate)
	// No prow_ga_raw_test_data rows, so the 30-day GA window has no snapshot.

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-ga-nosnapshot-aws", release, vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] GA date without snapshot test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-ga-nosnapshot")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:ga-nosnapshot", "Storage", []string{"PVC"})

	baseStart := utils.GAWindowStart(gaDate, 30)
	baseEnd := utils.GAWindowEnd(gaDate)
	// The prefix sum is read at [baseStart-1, baseEnd-1], so seed cumulative counts at both bounds.
	createCumulativeSummary(t, dbc, baseStart.AddDays(-1), release, test.ID, job.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseEnd.AddDays(-1), release, test.ID, job.ID, suite.ID, 10, 8, 1)

	ts := baseStart.AddDays(10).In(time.UTC)
	run := createProwJobRunForCR(t, dbc, job.ID, release, ts)
	runID := strconv.FormatUint(uint64(run.ID), 10)
	createProwJobRunTest(t, dbc, run.ID, job.ID, test.ID, &suite.ID, 1, release, ts)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.BaseRelease = reqopts.Release{Name: release, Start: baseStart.In(time.UTC), End: gaDate.In(time.UTC)}
	opts.TestIDOptions = []reqopts.TestIdentification{{TestID: tow.UniqueID}}
	opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}

	result, errs := provider.QueryBaseJobRunTestStatus(context.Background(), opts)
	require.Empty(t, errs)
	require.Len(t, result, 1)
	summaries := result[utils.NormalizeProwJobName(job.Name)]
	require.Len(t, summaries, 1)
	assert.Equal(t, 10, summaries[0].Stats.Total(), "cumulative statistics cover the GA window when no snapshot exists")
	assert.Equal(t, 8, summaries[0].Stats.SuccessCount)
	assert.Equal(t, 1, summaries[0].Stats.FailureCount)
	assert.Equal(t, 1, summaries[0].Stats.FlakeCount)
	require.Len(t, summaries[0].JobRuns, 1)
	assert.Equal(t, runID, summaries[0].JobRuns[0].ProwJobRunID)
}

func TestTestDetailsReport_AggregateBaseStats(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-td-agg-aws", release, vc)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] aggregate base stats test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-td-agg")
	tow := createTestOwnershipFull(t, dbc, test.ID, &suite.ID, "openshift-tests:td-agg", "Storage", []string{"PVC"}, uintPtr(42))

	// Base: aggregate data only (cumulative summaries, no prow_job_run_tests)
	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	// runs=20, successes=15, flakes=2
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 80, 75, 3)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 100, 90, 5)

	// Sample: per-run data (3 passes + 1 failure)
	sampleTS1 := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	sampleTS2 := time.Date(2024, 6, 6, 12, 0, 0, 0, time.UTC)
	sampleTS3 := time.Date(2024, 6, 7, 12, 0, 0, 0, time.UTC)
	sampleTS4 := time.Date(2024, 6, 8, 12, 0, 0, 0, time.UTC)

	run1 := createProwJobRunForCR(t, dbc, job.ID, release, sampleTS1)
	run2 := createProwJobRunForCR(t, dbc, job.ID, release, sampleTS2)
	run3 := createProwJobRunForCR(t, dbc, job.ID, release, sampleTS3)
	run4 := createProwJobRunForCR(t, dbc, job.ID, release, sampleTS4)
	require.NoError(t, dbc.DB.Model(&models.ProwJobRun{}).
		Where("id = ? AND prow_job_release = ? AND timestamp = ?", run4.ID, release, sampleTS4).
		Update("test_failures", 12).Error)
	setJobRunLabels(t, dbc, run4.ID, []string{"KubeletVersionSkew"})

	createProwJobRunTest(t, dbc, run1.ID, job.ID, test.ID, &suite.ID, 1, release, sampleTS1)
	createProwJobRunTest(t, dbc, run2.ID, job.ID, test.ID, &suite.ID, 1, release, sampleTS2)
	createProwJobRunTest(t, dbc, run3.ID, job.ID, test.ID, &suite.ID, 1, release, sampleTS3)
	createProwJobRunTest(t, dbc, run4.ID, job.ID, test.ID, &suite.ID, 12, release, sampleTS4)

	variants := map[string]string{"Platform": "aws", "Network": "ovn"}
	opts := testDetailsReqOptions(tow.UniqueID, variants)

	provider := postgres.NewPostgresProvider(dbc, nil)
	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateTestDetailsReport(context.Background())
	require.Empty(t, errs)

	require.Len(t, report.Analyses, 1)
	analysis := report.Analyses[0]

	require.NotNil(t, analysis.BaseStats, "base stats should be populated from aggregate data")
	assert.Equal(t, 20, analysis.BaseStats.Total(), "base total should be prefix-sum delta")
	assert.Equal(t, 15, analysis.BaseStats.SuccessCount)

	assert.Equal(t, 4, analysis.SampleStats.Total(), "sample should have 4 runs")
	assert.Equal(t, 3, analysis.SampleStats.SuccessCount)
	assert.Equal(t, 1, analysis.SampleStats.FailureCount)

	require.Len(t, analysis.JobStats, 1)
	jobStat := analysis.JobStats[0]
	assert.Empty(t, jobStat.BaseJobRunStats, "aggregate base should have no individual runs")
	assert.Len(t, jobStat.SampleJobRunStats, 4, "sample should have 4 individual runs")
	assert.Equal(t, 12, jobStat.SampleJobRunStats[3].TestFailures,
		"sample job run should carry its stored failure count")
	assert.Equal(t, []string{"KubeletVersionSkew"}, jobStat.SampleJobRunStats[3].JobLabels,
		"failed run should carry its PostgreSQL job labels into test details")

	assert.Equal(t, "Storage", report.JiraComponent)
	require.NotNil(t, report.JiraComponentID)
	assert.Equal(t, 0, report.JiraComponentID.Cmp(new(big.Rat).SetUint64(42)))
	assert.Equal(t, test.Name, report.TestName)
}

// TestGetTestDetails_DevModePostAnalysis guards against GetTestDetails skipping post-analysis when
// DEV_MODE bypasses the cache, which left triaged regressions looking untriaged in test details.
func TestGetTestDetails_DevModePostAnalysis(t *testing.T) {
	t.Setenv("DEV_MODE", "1")
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-td-devmode-aws", release, vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] dev mode post-analysis test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-td-devmode")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:td-devmode", "Storage", []string{"PVC"})

	createCumulativeSummary(t, dbc, civil.Date{Year: 2024, Month: 5, Day: 14}, release, test.ID, job.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, civil.Date{Year: 2024, Month: 6, Day: 1}, release, test.ID, job.ID, suite.ID, 100, 100, 0)
	for i := range 10 {
		timestamp := time.Date(2024, 6, 2+i, 12, 0, 0, 0, time.UTC)
		run := createProwJobRunForCR(t, dbc, job.ID, release, timestamp)
		createProwJobRunTest(t, dbc, run.ID, job.ID, test.ID, &suite.ID, 12, release, timestamp)
	}

	reg := intutil.CreateTestRegression(t, dbc, test.Name, release, func(r *models.TestRegression) {
		r.TestID = tow.UniqueID
		r.Variants = pq.StringArray{"Platform:aws", "Network:ovn"}
	})
	intutil.CreateTriage(t, dbc, "https://issues.example.com/DEVMODE-1", intutil.WithRegressions(reg))

	variants := map[string]string{"Platform": "aws", "Network": "ovn"}
	provider := postgres.NewPostgresProvider(dbc, nil)
	report, errs := componentreadiness.GetTestDetails(context.Background(), provider, dbc,
		testDetailsReqOptions(tow.UniqueID, variants), nil, "http://localhost")
	require.Empty(t, errs)

	require.Len(t, report.Analyses, 1)
	analysis := report.Analyses[0]
	assert.Equal(t, crtest.ExtremeTriagedRegression, analysis.ReportStatus,
		"post-analysis should downgrade the triaged extreme regression")
	require.NotNil(t, analysis.Regression)
	assert.Equal(t, reg.ID, analysis.Regression.ID)
	assert.Len(t, analysis.Regression.Triages, 1)
	assert.NotEmpty(t, analysis.Links["test_details"], "post-analysis should inject the test details link")
}

func TestQuerySampleJobRunTestStatus_PRFilterGroupsByReleaseJobName(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"
	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	jobNames := []string{
		"openshift-origin-123-ci-4.16-e2e-aws-ovn",
		"openshift-origin-456-ci-4.16-e2e-aws-ovn",
	}
	jobs := []models.ProwJob{
		createProwJobWithVC(t, dbc, jobNames[0], release, vc),
		createProwJobWithVC(t, dbc, jobNames[1], release, vc),
	}
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] release job name test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-release-job-name")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:release-job-name", "Storage", []string{"PVC"})
	pr := models.ProwPullRequest{Org: "openshift", Repo: "origin", Number: 123, SHA: "release-job-name-pr-123"}
	require.NoError(t, dbc.DB.Create(&pr).Error)
	releaseJobName := "periodic-ci-openshift-origin-master-nightly-4.16-e2e-aws-ovn"

	for i, job := range jobs {
		timestamp := time.Date(2024, 6, 5+i, 12, 0, 0, 0, time.UTC)
		run := createProwJobRunForCR(t, dbc, job.ID, release, timestamp)
		createProwJobRunTest(t, dbc, run.ID, job.ID, test.ID, &suite.ID, 1, release, timestamp)
		require.NoError(t, dbc.DB.Create(&models.ProwJobRunProwPullRequest{
			ProwJobRunID: run.ID, ProwPullRequestID: pr.ID,
			ProwJobRunRelease: release, ProwJobRunTimestamp: timestamp,
		}).Error)
		annotationValue := releaseJobName
		if i == 0 {
			annotationValue += ",release-4.16"
		}
		require.NoError(t, dbc.DB.Create(&models.ProwJobRunAnnotation{
			ProwJobRunID: run.ID, Key: "releaseJobName", Value: annotationValue,
			ProwJobRunRelease: release, ProwJobRunTimestamp: timestamp,
		}).Error)
	}

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := testDetailsReqOptions(tow.UniqueID, map[string]string{"Platform": "aws", "Network": "ovn"})
	includeVariants := map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}}
	opts.SampleRelease.PullRequestOptions = &reqopts.PullRequest{Org: "openshift", Repo: "origin", PRNumber: "123"}
	filtered, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts, includeVariants,
		opts.SampleRelease.Start, opts.SampleRelease.End)
	require.Empty(t, errs)
	require.Len(t, filtered, 1, "PR-filtered runs should share their annotated release job grouping")
	assert.Contains(t, filtered, utils.NormalizeProwJobName(releaseJobName))

	opts.SampleRelease.PullRequestOptions = nil
	unfiltered, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts, includeVariants,
		opts.SampleRelease.Start, opts.SampleRelease.End)
	require.Empty(t, errs)
	assert.Len(t, unfiltered, 2, "without a PR filter, runs should retain their Prow job names")
}

func TestTestDetailsReport_LifecycleFilteredTestFailures(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-td-lf-mass-aws", release, vc)

	blockingTest1 := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] blocking test 1")
	blockingTest2 := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] blocking test 2")
	informingTest1 := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] informing test 1")
	informingTest2 := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] informing test 2")
	informingTest3 := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] informing test 3")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-td-lf-mass")
	tow := createTestOwnership(t, dbc, blockingTest1.ID, &suite.ID, "openshift-tests:td-lf-mass-1", "Storage", []string{"PVC"})
	createTestOwnership(t, dbc, blockingTest2.ID, &suite.ID, "openshift-tests:td-lf-mass-2", "Storage", []string{"PVC"})
	createTestOwnership(t, dbc, informingTest1.ID, &suite.ID, "openshift-tests:td-lf-mass-3", "Storage", []string{"PVC"})
	createTestOwnership(t, dbc, informingTest2.ID, &suite.ID, "openshift-tests:td-lf-mass-4", "Storage", []string{"PVC"})
	createTestOwnership(t, dbc, informingTest3.ID, &suite.ID, "openshift-tests:td-lf-mass-5", "Storage", []string{"PVC"})

	// Base: aggregate data
	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	createCumulativeSummary(t, dbc, baseLookupStart, release, blockingTest1.ID, job.ID, suite.ID, 80, 75, 3)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, blockingTest1.ID, job.ID, suite.ID, 100, 90, 5)

	// Sample: one run with 2 blocking failures and 3 informing failures.
	// Pre-computed test_failures = 5 (all lifecycles combined).
	sampleTS := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	run := createProwJobRunForCR(t, dbc, job.ID, release, sampleTS)
	require.NoError(t, dbc.DB.Model(&models.ProwJobRun{}).
		Where("id = ? AND prow_job_release = ? AND timestamp = ?", run.ID, release, sampleTS).
		Update("test_failures", 5).Error)

	createProwJobRunTestWithLifecycle(t, dbc, run.ID, job.ID, blockingTest1.ID, &suite.ID, 12, release, sampleTS, "blocking")
	createProwJobRunTestWithLifecycle(t, dbc, run.ID, job.ID, blockingTest2.ID, &suite.ID, 12, release, sampleTS, "blocking")
	createProwJobRunTestWithLifecycle(t, dbc, run.ID, job.ID, informingTest1.ID, &suite.ID, 12, release, sampleTS, "informing")
	createProwJobRunTestWithLifecycle(t, dbc, run.ID, job.ID, informingTest2.ID, &suite.ID, 12, release, sampleTS, "informing")
	createProwJobRunTestWithLifecycle(t, dbc, run.ID, job.ID, informingTest3.ID, &suite.ID, 12, release, sampleTS, "informing")

	variants := map[string]string{"Platform": "aws", "Network": "ovn"}

	t.Run("lifecycle filter counts only matching failures", func(t *testing.T) {
		opts := testDetailsReqOptions(tow.UniqueID, variants)
		opts.Lifecycles = []string{"blocking"}

		provider := postgres.NewPostgresProvider(dbc, nil)
		generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
		report, errs := generator.GenerateTestDetailsReport(context.Background())
		require.Empty(t, errs)

		require.Len(t, report.Analyses, 1)
		require.Len(t, report.Analyses[0].JobStats, 1)
		require.Len(t, report.Analyses[0].JobStats[0].SampleJobRunStats, 1)

		assert.Equal(t, 2, report.Analyses[0].JobStats[0].SampleJobRunStats[0].TestFailures,
			"lifecycle-filtered test_failures should count only blocking failures")
	})

	t.Run("no lifecycle filter uses pre-computed total", func(t *testing.T) {
		opts := testDetailsReqOptions(tow.UniqueID, variants)

		provider := postgres.NewPostgresProvider(dbc, nil)
		generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
		report, errs := generator.GenerateTestDetailsReport(context.Background())
		require.Empty(t, errs)

		require.Len(t, report.Analyses, 1)
		require.Len(t, report.Analyses[0].JobStats, 1)
		require.Len(t, report.Analyses[0].JobStats[0].SampleJobRunStats, 1)

		assert.Equal(t, 5, report.Analyses[0].JobStats[0].SampleJobRunStats[0].TestFailures,
			"unfiltered test_failures should use pre-computed total from prow_job_runs")
	})
}

func TestQuerySampleJobRunTestStatus_PRLifecycleFailureCountUsesRunRelease(t *testing.T) {
	dbc := crTestDB(t)
	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-pr-lifecycle-release", "4.17", vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] PR lifecycle release test")
	informingTest := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] PR lifecycle informing test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-pr-lifecycle-release")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:pr-lifecycle-release", "Storage", []string{"PVC"})
	pr := models.ProwPullRequest{Org: "openshift", Repo: "origin", Number: 234, SHA: "pr-lifecycle-release-sha"}
	require.NoError(t, dbc.DB.Create(&pr).Error)

	runTime := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	run := createProwJobRunForCR(t, dbc, job.ID, "4.17", runTime)
	createProwJobRunTestWithLifecycle(t, dbc, run.ID, job.ID, test.ID, &suite.ID, 12, "4.17", runTime, "blocking")
	createProwJobRunTestWithLifecycle(t, dbc, run.ID, job.ID, informingTest.ID, &suite.ID, 12, "4.17", runTime, "informing")
	require.NoError(t, dbc.DB.Create(&models.ProwJobRunProwPullRequest{
		ProwJobRunID: run.ID, ProwPullRequestID: pr.ID,
		ProwJobRunRelease: "4.17", ProwJobRunTimestamp: runTime,
	}).Error)

	opts := testDetailsReqOptions(tow.UniqueID, map[string]string{"Platform": "aws", "Network": "ovn"})
	opts.Lifecycles = []string{"blocking"}
	opts.SampleRelease.PullRequestOptions = &reqopts.PullRequest{Org: "openshift", Repo: "origin", PRNumber: "234"}
	provider := postgres.NewPostgresProvider(dbc, nil)
	details, errs := provider.QuerySampleJobRunTestStatus(context.Background(), opts,
		opts.VariantOption.IncludeVariants, opts.SampleRelease.Start, opts.SampleRelease.End)
	require.Empty(t, errs)

	var jobRuns []crstatus.JobRunDetail
	for _, summaries := range details {
		for _, summary := range summaries {
			jobRuns = append(jobRuns, summary.JobRuns...)
		}
	}
	require.Len(t, jobRuns, 1)
	assert.Equal(t, 1, jobRuns[0].TestFailures,
		"lifecycle failure count should use the run's 4.17 release, even though the request selects 4.16")
}

func TestTestDetailsReport_LastFailureTracking(t *testing.T) {
	t.Run("last failure populated from sample failures", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-td-lf-aws", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] last failure tracking test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-td-lf")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:td-lf", "Storage", []string{"PVC"})

		// Base: aggregate data
		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 100, 90, 5)

		// Sample: 2 passes and 1 failure at known timestamps
		passTS1 := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
		failTS := time.Date(2024, 6, 8, 14, 30, 0, 0, time.UTC)
		passTS2 := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)

		runPass1 := createProwJobRunForCR(t, dbc, job.ID, release, passTS1)
		runFail := createProwJobRunForCR(t, dbc, job.ID, release, failTS)
		runPass2 := createProwJobRunForCR(t, dbc, job.ID, release, passTS2)

		createProwJobRunTest(t, dbc, runPass1.ID, job.ID, test.ID, &suite.ID, 1, release, passTS1)
		createProwJobRunTest(t, dbc, runFail.ID, job.ID, test.ID, &suite.ID, 12, release, failTS)
		createProwJobRunTest(t, dbc, runPass2.ID, job.ID, test.ID, &suite.ID, 1, release, passTS2)

		variants := map[string]string{"Platform": "aws", "Network": "ovn"}
		opts := testDetailsReqOptions(tow.UniqueID, variants)

		provider := postgres.NewPostgresProvider(dbc, nil)
		generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
		report, errs := generator.GenerateTestDetailsReport(context.Background())
		require.Empty(t, errs)

		require.Len(t, report.Analyses, 1)
		require.NotNil(t, report.Analyses[0].LastFailure, "LastFailure should be set when sample has failures")
		assert.Equal(t, failTS, *report.Analyses[0].LastFailure,
			"LastFailure should equal the failing run's timestamp: got %v, want %v",
			*report.Analyses[0].LastFailure, failTS)
	})

	t.Run("last failure nil when all sample runs pass", func(t *testing.T) {
		dbc := crTestDB(t)
		release := "4.16"

		vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
		job := createProwJobWithVC(t, dbc, "periodic-td-lf-pass-aws", release, vc)

		test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] last failure nil test")
		suite := intutil.CreateSuite(t, dbc, "openshift-tests-td-lf-pass")
		tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:td-lf-pass", "Storage", []string{"PVC"})

		// Base: aggregate data
		baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
		baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
		createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 80, 75, 3)
		createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 100, 90, 5)

		// Sample: all passes
		passTS1 := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
		passTS2 := time.Date(2024, 6, 8, 12, 0, 0, 0, time.UTC)

		runPass1 := createProwJobRunForCR(t, dbc, job.ID, release, passTS1)
		runPass2 := createProwJobRunForCR(t, dbc, job.ID, release, passTS2)

		createProwJobRunTest(t, dbc, runPass1.ID, job.ID, test.ID, &suite.ID, 1, release, passTS1)
		createProwJobRunTest(t, dbc, runPass2.ID, job.ID, test.ID, &suite.ID, 1, release, passTS2)

		variants := map[string]string{"Platform": "aws", "Network": "ovn"}
		opts := testDetailsReqOptions(tow.UniqueID, variants)

		provider := postgres.NewPostgresProvider(dbc, nil)
		generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
		report, errs := generator.GenerateTestDetailsReport(context.Background())
		require.Empty(t, errs)

		require.Len(t, report.Analyses, 1)
		assert.Nil(t, report.Analyses[0].LastFailure, "LastFailure should be nil when all sample runs pass")
	})
}

func TestTestDetailsReport_FlakeAsFailure(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-td-faf-aws", release, vc)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] flake as failure test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-td-faf")
	tow := createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:td-faf", "Storage", []string{"PVC"})

	// Base: per-run data with flakes (5 passes, 1 failure, 2 flakes)
	baseTS1 := time.Date(2024, 5, 16, 12, 0, 0, 0, time.UTC)
	baseTS2 := time.Date(2024, 5, 17, 12, 0, 0, 0, time.UTC)
	baseTS3 := time.Date(2024, 5, 18, 12, 0, 0, 0, time.UTC)
	baseTS4 := time.Date(2024, 5, 19, 12, 0, 0, 0, time.UTC)
	baseTS5 := time.Date(2024, 5, 20, 12, 0, 0, 0, time.UTC)
	baseTS6 := time.Date(2024, 5, 21, 12, 0, 0, 0, time.UTC)
	baseTS7 := time.Date(2024, 5, 22, 12, 0, 0, 0, time.UTC)
	baseTS8 := time.Date(2024, 5, 23, 12, 0, 0, 0, time.UTC)

	for _, ts := range []time.Time{baseTS1, baseTS2, baseTS3, baseTS4, baseTS5} {
		run := createProwJobRunForCR(t, dbc, job.ID, release, ts)
		createProwJobRunTest(t, dbc, run.ID, job.ID, test.ID, &suite.ID, 1, release, ts)
	}
	baseFailRun := createProwJobRunForCR(t, dbc, job.ID, release, baseTS6)
	createProwJobRunTest(t, dbc, baseFailRun.ID, job.ID, test.ID, &suite.ID, 12, release, baseTS6)
	for _, ts := range []time.Time{baseTS7, baseTS8} {
		run := createProwJobRunForCR(t, dbc, job.ID, release, ts)
		createProwJobRunTest(t, dbc, run.ID, job.ID, test.ID, &suite.ID, 13, release, ts)
	}
	// Base statistics come from the authoritative cumulative summaries; the raw runs above
	// only provide individual run details. Counts mirror the raw fixture: 5 passes, 1 failure,
	// 2 flakes across 8 runs.
	createCumulativeSummary(t, dbc, civil.Date{Year: 2024, Month: 5, Day: 14}, release, test.ID, job.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, civil.Date{Year: 2024, Month: 6, Day: 1}, release, test.ID, job.ID, suite.ID, 8, 5, 2, withFailures(1))

	// Sample: per-run data with flakes (4 passes, 1 failure, 1 flake)
	sampleTS1 := time.Date(2024, 6, 5, 12, 0, 0, 0, time.UTC)
	sampleTS2 := time.Date(2024, 6, 6, 12, 0, 0, 0, time.UTC)
	sampleTS3 := time.Date(2024, 6, 7, 12, 0, 0, 0, time.UTC)
	sampleTS4 := time.Date(2024, 6, 8, 12, 0, 0, 0, time.UTC)
	sampleTS5 := time.Date(2024, 6, 9, 12, 0, 0, 0, time.UTC)
	sampleTS6 := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)

	for _, ts := range []time.Time{sampleTS1, sampleTS2, sampleTS3, sampleTS4} {
		run := createProwJobRunForCR(t, dbc, job.ID, release, ts)
		createProwJobRunTest(t, dbc, run.ID, job.ID, test.ID, &suite.ID, 1, release, ts)
	}
	sampleFailRun := createProwJobRunForCR(t, dbc, job.ID, release, sampleTS5)
	createProwJobRunTest(t, dbc, sampleFailRun.ID, job.ID, test.ID, &suite.ID, 12, release, sampleTS5)
	sampleFlakeRun := createProwJobRunForCR(t, dbc, job.ID, release, sampleTS6)
	createProwJobRunTest(t, dbc, sampleFlakeRun.ID, job.ID, test.ID, &suite.ID, 13, release, sampleTS6)

	variants := map[string]string{"Platform": "aws", "Network": "ovn"}

	// Run with FlakeAsFailure=false
	optsFalse := testDetailsReqOptions(tow.UniqueID, variants)
	optsFalse.AdvancedOption.FlakeAsFailure = false

	provider := postgres.NewPostgresProvider(dbc, nil)
	genFalse := componentreadiness.NewComponentReportGenerator(provider, optsFalse, dbc, nil, "")
	reportFalse, errs := genFalse.GenerateTestDetailsReport(context.Background())
	require.Empty(t, errs)

	// Run with FlakeAsFailure=true
	optsTrue := testDetailsReqOptions(tow.UniqueID, variants)
	optsTrue.AdvancedOption.FlakeAsFailure = true

	genTrue := componentreadiness.NewComponentReportGenerator(provider, optsTrue, dbc, nil, "")
	reportTrue, errs := genTrue.GenerateTestDetailsReport(context.Background())
	require.Empty(t, errs)

	require.Len(t, reportFalse.Analyses, 1)
	require.Len(t, reportTrue.Analyses, 1)

	baseFalse := reportFalse.Analyses[0].BaseStats
	baseTrue := reportTrue.Analyses[0].BaseStats
	assert.Equal(t, 8, baseFalse.Total(), "base stats cover the whole cumulative window")
	assert.Equal(t, 5, baseFalse.SuccessCount)
	assert.Equal(t, 1, baseFalse.FailureCount)
	assert.Equal(t, 2, baseFalse.FlakeCount)
	// Assert the rate the report publishes, not one recomputed from the counts, so a stale
	// SuccessRate in the response cannot slip through.
	assert.InDelta(t, 7.0/8.0, baseFalse.SuccessRate, 0.0001, "published base rate counts flakes as passing")
	assert.InDelta(t, 5.0/8.0, baseTrue.SuccessRate, 0.0001, "published base rate counts flakes as failures")

	sampleFalse := reportFalse.Analyses[0].SampleStats
	sampleTrue := reportTrue.Analyses[0].SampleStats

	// Raw counts should be the same regardless of FlakeAsFailure
	assert.Equal(t, sampleFalse.FailureCount, sampleTrue.FailureCount, "raw FailureCount should be the same")
	assert.Equal(t, sampleFalse.FlakeCount, sampleTrue.FlakeCount, "raw FlakeCount should be the same")
	assert.Equal(t, sampleFalse.SuccessCount, sampleTrue.SuccessCount, "raw SuccessCount should be the same")

	// SuccessRate should differ: FlakeAsFailure=true counts flakes as failures, lowering the rate
	assert.Greater(t, sampleFalse.SuccessRate, sampleTrue.SuccessRate,
		"SuccessRate with FlakeAsFailure=false (%f) should be higher than with true (%f)",
		sampleFalse.SuccessRate, sampleTrue.SuccessRate)
}

// --- GenerateReport Tests ---
//
// These tests exercise the full GenerateReport pipeline, which uses the combined
// query path (QueryTestStatus) when the postgres provider is used. Each
// test seeds both base and sample data, calls GenerateReport, and asserts on the
// resulting ComponentReport structure.

func TestGenerateReport_NoRegression(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-noreg", release, vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] no regression test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-noreg")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:noreg", "Storage", []string{"PVC"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// Base: 100 runs, 90 success, 0 flakes → 90% pass rate
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 100, 90, 0)
	// Sample: 100 runs, 90 success, 0 flakes → same pass rate as base
	createCumulativeSummary(t, dbc, sampleLookupStart, release, test.ID, job.ID, suite.ID, 100, 90, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, test.ID, job.ID, suite.ID, 200, 180, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.AdvancedOption.Confidence = 95
	opts.IncludeAllTests = true
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateReport(context.Background())
	require.Empty(t, errs)

	row := findReportRow(t, report, "Storage")
	col := findReportColumn(t, row, map[string]string{"Platform": "aws"})
	assert.GreaterOrEqual(t, int(col.Status), int(crtest.NotSignificant), "same pass rate should not be a regression")
	assert.Empty(t, col.RegressedTests)
	tests := filterReportPlaceholders(col.AllTests)
	require.Len(t, tests, 1)
	assert.Equal(t, 100, tests[0].SampleStats.Total())
	assert.Equal(t, 90, tests[0].SampleStats.SuccessCount)
	require.NotNil(t, tests[0].BaseStats)
	assert.Equal(t, 100, tests[0].BaseStats.Total())
	assert.Equal(t, 90, tests[0].BaseStats.SuccessCount)
}

func TestGenerateReport_RegressionDetected(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-reg", release, vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] regression test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-reg")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:reg-test", "Storage", []string{"PVC"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// Base: 200 runs, 190 success → 95% pass rate
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 200, 190, 0)
	// Sample: 200 runs, 140 success → 70% pass rate (25% drop, >15% threshold for extreme)
	createCumulativeSummary(t, dbc, sampleLookupStart, release, test.ID, job.ID, suite.ID, 200, 190, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, test.ID, job.ID, suite.ID, 400, 330, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.AdvancedOption.Confidence = 95
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateReport(context.Background())
	require.Empty(t, errs)

	row := findReportRow(t, report, "Storage")
	col := findReportColumn(t, row, map[string]string{"Platform": "aws"})
	assert.Equal(t, crtest.ExtremeRegression, col.Status, "95%→70% should be extreme regression")
	require.Len(t, col.RegressedTests, 1)
	assert.Equal(t, crtest.ExtremeRegression, col.RegressedTests[0].ReportStatus)
	assert.Equal(t, 200, col.RegressedTests[0].SampleStats.Total())
	require.NotNil(t, col.RegressedTests[0].BaseStats)
	assert.Equal(t, 200, col.RegressedTests[0].BaseStats.Total())
}

func TestGenerateReport_DifferentReleases(t *testing.T) {
	dbc := crTestDB(t)
	baseRelease := "4.16"
	sampleRelease := "4.17"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	baseJob := createProwJobWithVC(t, dbc, "periodic-e2e-aws-base-xr-report", baseRelease, vc)
	sampleJob := createProwJobWithVC(t, dbc, "periodic-e2e-aws-sample-xr-report", sampleRelease, vc)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] cross-release report test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-xr-report")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:xr-report", "Storage", []string{"PVC"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// Base: 100 runs, 90 success (baseRelease)
	createCumulativeSummary(t, dbc, baseLookupStart, baseRelease, test.ID, baseJob.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, baseRelease, test.ID, baseJob.ID, suite.ID, 100, 90, 0)

	// Sample: 100 runs, 88 success (sampleRelease)
	createCumulativeSummary(t, dbc, sampleLookupStart, sampleRelease, test.ID, sampleJob.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, sampleRelease, test.ID, sampleJob.ID, suite.ID, 100, 88, 0)

	// Distractor data in baseRelease at sample dates should not leak into sample results
	createCumulativeSummary(t, dbc, sampleLookupStart, baseRelease, test.ID, baseJob.ID, suite.ID, 100, 90, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, baseRelease, test.ID, baseJob.ID, suite.ID, 1000, 900, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := reqopts.RequestOptions{
		ReleaseOptions: reqopts.ReleaseOptions{BaseRelease: reqopts.Release{
			Name:  baseRelease,
			Start: time.Date(2024, 5, 15, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
		}, SampleRelease: reqopts.Release{
			Name:  sampleRelease,
			Start: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC),
		}},
		AnalysisOptions: reqopts.AnalysisOptions{VariantOption: reqopts.Variants{
			DBGroupBy:       sets.New[string]("Platform", "Network"),
			ColumnGroupBy:   sets.New[string]("Platform"),
			IncludeVariants: map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}},
		}, AdvancedOption: reqopts.Advanced{
			MinimumFailure: 1,
			Confidence:     95,
		}},
		ReportContentOptions: reqopts.ReportContentOptions{IncludeAllTests: true},
	}

	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateReport(context.Background())
	require.Empty(t, errs)

	row := findReportRow(t, report, "Storage")
	col := findReportColumn(t, row, map[string]string{"Platform": "aws"})
	tests := filterReportPlaceholders(col.AllTests)
	require.Len(t, tests, 1)
	assert.Equal(t, 100, tests[0].SampleStats.Total(), "sample should use sampleRelease data only")
	assert.Equal(t, 88, tests[0].SampleStats.SuccessCount)
	require.NotNil(t, tests[0].BaseStats)
	assert.Equal(t, 100, tests[0].BaseStats.Total(), "base should use baseRelease data only")
	assert.Equal(t, 90, tests[0].BaseStats.SuccessCount)
}

func TestGenerateReport_MissingSampleAndBasis(t *testing.T) {
	dbc := crTestDB(t)
	baseRelease := "4.16"
	sampleRelease := "4.17"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	baseJob := createProwJobWithVC(t, dbc, "periodic-base-missing-report", baseRelease, vc)
	sampleJob := createProwJobWithVC(t, dbc, "periodic-sample-missing-report", sampleRelease, vc)

	baseOnlyTest := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] base-only report test")
	sampleOnlyTest := intutil.CreateTest(t, dbc, "openshift-tests:[sig-network] sample-only report test")
	sharedTest := intutil.CreateTest(t, dbc, "openshift-tests:[sig-auth] shared report test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-missing-report")

	createTestOwnership(t, dbc, baseOnlyTest.ID, &suite.ID, "openshift-tests:base-only-rep", "OldComponent", []string{"Legacy"})
	createTestOwnership(t, dbc, sampleOnlyTest.ID, &suite.ID, "openshift-tests:sample-only-rep", "NewComponent", []string{"Fresh"})
	createTestOwnership(t, dbc, sharedTest.ID, &suite.ID, "openshift-tests:shared-rep", "SharedComponent", []string{"Common"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// baseOnlyTest: data only in base release
	createCumulativeSummary(t, dbc, baseLookupStart, baseRelease, baseOnlyTest.ID, baseJob.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, baseRelease, baseOnlyTest.ID, baseJob.ID, suite.ID, 100, 90, 0)

	// sampleOnlyTest: data only in sample release
	createCumulativeSummary(t, dbc, sampleLookupStart, sampleRelease, sampleOnlyTest.ID, sampleJob.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, sampleRelease, sampleOnlyTest.ID, sampleJob.ID, suite.ID, 100, 90, 0)

	// sharedTest: data in both releases
	createCumulativeSummary(t, dbc, baseLookupStart, baseRelease, sharedTest.ID, baseJob.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, baseRelease, sharedTest.ID, baseJob.ID, suite.ID, 100, 90, 0)
	createCumulativeSummary(t, dbc, sampleLookupStart, sampleRelease, sharedTest.ID, sampleJob.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, sampleRelease, sharedTest.ID, sampleJob.ID, suite.ID, 100, 90, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := reqopts.RequestOptions{
		ReleaseOptions: reqopts.ReleaseOptions{BaseRelease: reqopts.Release{
			Name:  baseRelease,
			Start: time.Date(2024, 5, 15, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
		}, SampleRelease: reqopts.Release{
			Name:  sampleRelease,
			Start: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC),
		}},
		AnalysisOptions: reqopts.AnalysisOptions{VariantOption: reqopts.Variants{
			DBGroupBy:       sets.New[string]("Platform", "Network"),
			ColumnGroupBy:   sets.New[string]("Platform"),
			IncludeVariants: map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}},
		}, AdvancedOption: reqopts.Advanced{
			MinimumFailure: 1,
			Confidence:     95,
		}},
	}

	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateReport(context.Background())
	require.Empty(t, errs)

	// Test that exists in base but not sample should show MissingSample
	oldRow := findReportRow(t, report, "OldComponent")
	oldCol := findReportColumn(t, oldRow, map[string]string{"Platform": "aws"})
	assert.Equal(t, crtest.MissingSample, oldCol.Status)
	assert.Empty(t, oldCol.RegressedTests, "MissingSample should not appear in regressed tests")

	// Test that exists in sample but not base should show MissingBasis
	newRow := findReportRow(t, report, "NewComponent")
	newCol := findReportColumn(t, newRow, map[string]string{"Platform": "aws"})
	assert.Equal(t, crtest.MissingBasis, newCol.Status)

	// Test that exists in both should be assessed normally
	sharedRow := findReportRow(t, report, "SharedComponent")
	sharedCol := findReportColumn(t, sharedRow, map[string]string{"Platform": "aws"})
	assert.NotEqual(t, crtest.MissingBasis, sharedCol.Status, "shared test has base data")
	assert.NotEqual(t, crtest.MissingSample, sharedCol.Status, "shared test has sample data")
	assert.GreaterOrEqual(t, int(sharedCol.Status), int(crtest.NotSignificant))
}

func TestGenerateReport_VariantGroupingCollapse(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc1 := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:ha"})
	vc2 := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:single"})
	job1 := createProwJobWithVC(t, dbc, "periodic-e2e-aws-ha-grp", release, vc1)
	job2 := createProwJobWithVC(t, dbc, "periodic-e2e-aws-single-grp", release, vc2)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] grouping report test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-grp-report")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:grp-report", "Storage", []string{"PVC"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// job1 (ha): base 60 runs/55 success, sample 50 runs/45 success
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job1.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job1.ID, suite.ID, 60, 55, 0)
	createCumulativeSummary(t, dbc, sampleLookupStart, release, test.ID, job1.ID, suite.ID, 60, 55, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, test.ID, job1.ID, suite.ID, 110, 100, 0)

	// job2 (single): base 40 runs/35 success, sample 50 runs/46 success
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job2.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job2.ID, suite.ID, 40, 35, 0)
	createCumulativeSummary(t, dbc, sampleLookupStart, release, test.ID, job2.ID, suite.ID, 40, 35, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, test.ID, job2.ID, suite.ID, 90, 81, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.AdvancedOption.Confidence = 95
	opts.IncludeAllTests = true
	opts.VariantOption.DBGroupBy = sets.New[string]("Platform")
	opts.VariantOption.ColumnGroupBy = sets.New[string]("Platform")
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
	}

	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateReport(context.Background())
	require.Empty(t, errs)

	row := findReportRow(t, report, "Storage")
	col := findReportColumn(t, row, map[string]string{"Platform": "aws"})
	tests := filterReportPlaceholders(col.AllTests)
	require.Len(t, tests, 1, "both VCs should collapse into one test entry")

	// Sample: 50+50=100 runs, 45+46=91 success
	assert.Equal(t, 100, tests[0].SampleStats.Total(), "sample runs should aggregate across VCs")
	assert.Equal(t, 91, tests[0].SampleStats.SuccessCount)
	// Base: 60+40=100 runs, 55+35=90 success
	require.NotNil(t, tests[0].BaseStats)
	assert.Equal(t, 100, tests[0].BaseStats.Total(), "base runs should aggregate across VCs")
	assert.Equal(t, 90, tests[0].BaseStats.SuccessCount)
}

func TestGenerateReport_CrossVariantCompare(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vcHA := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:ha"})
	vcSingle := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:single"})
	jobHA := createProwJobWithVC(t, dbc, "periodic-e2e-aws-ha-xv-report", release, vcHA)
	jobSingle := createProwJobWithVC(t, dbc, "periodic-e2e-aws-single-xv-report", release, vcSingle)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] cross-variant report test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-xv-report")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:xv-report", "Storage", []string{"PVC"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// HA job (used for base side): 100 runs, 90 success in base period
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, jobHA.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, jobHA.ID, suite.ID, 100, 90, 0)
	createCumulativeSummary(t, dbc, sampleLookupStart, release, test.ID, jobHA.ID, suite.ID, 100, 90, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, test.ID, jobHA.ID, suite.ID, 200, 180, 0)

	// Single job (used for sample side): 80 runs, 72 success in sample period
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, jobSingle.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, jobSingle.ID, suite.ID, 80, 72, 0)
	createCumulativeSummary(t, dbc, sampleLookupStart, release, test.ID, jobSingle.ID, suite.ID, 80, 72, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, test.ID, jobSingle.ID, suite.ID, 160, 144, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.AdvancedOption.Confidence = 95
	opts.IncludeAllTests = true
	// Production cross-compare config: cross-compared variant NOT in DBGroupBy
	opts.VariantOption.DBGroupBy = sets.New[string]("Platform")
	opts.VariantOption.ColumnGroupBy = sets.New[string]("Platform")
	opts.VariantOption.VariantCrossCompare = []string{"Topology"}
	opts.VariantOption.CompareVariants = map[string][]string{"Topology": {"single"}}
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
		"Topology": {"ha"},
	}

	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateReport(context.Background())
	require.Empty(t, errs)

	row := findReportRow(t, report, "Storage")
	col := findReportColumn(t, row, map[string]string{"Platform": "aws"})
	tests := filterReportPlaceholders(col.AllTests)
	require.Len(t, tests, 1)

	// Sample uses single variant: 80 runs, 72 success from sample period
	assert.Equal(t, 80, tests[0].SampleStats.Total())
	assert.Equal(t, 72, tests[0].SampleStats.SuccessCount)
	// Base uses ha variant: 100 runs, 90 success from base period
	require.NotNil(t, tests[0].BaseStats)
	assert.Equal(t, 100, tests[0].BaseStats.Total())
	assert.Equal(t, 90, tests[0].BaseStats.SuccessCount)
}

func TestGenerateReport_DisjointVariantsBetweenBaseAndSample(t *testing.T) {
	dbc := crTestDB(t)
	baseRelease := "4.16"
	sampleRelease := "4.17"

	// Base has aws+ovn only; sample has aws+ovn AND gcp+sdn.
	// The combined query merges variant lookups from both sides. This test
	// verifies that the merge produces correct results when each side has
	// variant combinations the other lacks.
	vcAWS := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	vcGCP := createVariantCombination(t, dbc, []string{"Platform:gcp", "Network:sdn"})

	baseJob := createProwJobWithVC(t, dbc, "periodic-disjoint-base-aws", baseRelease, vcAWS)
	sampleJobAWS := createProwJobWithVC(t, dbc, "periodic-disjoint-sample-aws", sampleRelease, vcAWS)
	sampleJobGCP := createProwJobWithVC(t, dbc, "periodic-disjoint-sample-gcp", sampleRelease, vcGCP)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] disjoint variants test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-disjoint")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:disjoint", "Storage", []string{"PVC"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// Base: aws+ovn only, 100 runs, 90 success
	createCumulativeSummary(t, dbc, baseLookupStart, baseRelease, test.ID, baseJob.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, baseRelease, test.ID, baseJob.ID, suite.ID, 100, 90, 0)

	// Sample: aws+ovn 80 runs, 72 success
	createCumulativeSummary(t, dbc, sampleLookupStart, sampleRelease, test.ID, sampleJobAWS.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, sampleRelease, test.ID, sampleJobAWS.ID, suite.ID, 80, 72, 0)

	// Sample: gcp+sdn 60 runs, 54 success (no base counterpart)
	createCumulativeSummary(t, dbc, sampleLookupStart, sampleRelease, test.ID, sampleJobGCP.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, sampleRelease, test.ID, sampleJobGCP.ID, suite.ID, 60, 54, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := reqopts.RequestOptions{
		ReleaseOptions: reqopts.ReleaseOptions{BaseRelease: reqopts.Release{
			Name:  baseRelease,
			Start: time.Date(2024, 5, 15, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
		}, SampleRelease: reqopts.Release{
			Name:  sampleRelease,
			Start: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC),
		}},
		AnalysisOptions: reqopts.AnalysisOptions{VariantOption: reqopts.Variants{
			DBGroupBy:       sets.New[string]("Platform", "Network"),
			ColumnGroupBy:   sets.New[string]("Platform"),
			IncludeVariants: map[string][]string{"Platform": {"aws", "gcp"}, "Network": {"ovn", "sdn"}},
		}, AdvancedOption: reqopts.Advanced{
			MinimumFailure: 1,
			Confidence:     95,
		}},
	}

	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateReport(context.Background())
	require.Empty(t, errs)

	row := findReportRow(t, report, "Storage")

	// aws column: base has 100 runs, sample has 80 runs, both present
	awsCol := findReportColumn(t, row, map[string]string{"Platform": "aws"})
	assert.NotEqual(t, crtest.MissingBasis, awsCol.Status, "aws has base data")
	assert.NotEqual(t, crtest.MissingSample, awsCol.Status, "aws has sample data")
	assert.GreaterOrEqual(t, int(awsCol.Status), int(crtest.NotSignificant),
		"aws should have both base and sample data, not MissingSample/MissingBasis")

	// gcp column: sample has 60 runs, base has none -> MissingBasis
	gcpCol := findReportColumn(t, row, map[string]string{"Platform": "gcp"})
	assert.Equal(t, crtest.MissingBasis, gcpCol.Status,
		"gcp should be MissingBasis since base release has no gcp data")
}

func TestGenerateReport_EmptyBaseLookupStillReturnsSampleResults(t *testing.T) {
	dbc := crTestDB(t)
	baseRelease := "4.16"
	sampleRelease := "4.17"

	// Only create a variant combination for Topology:ha. There is no
	// Topology:single VC in the database, so the base-side variant lookup
	// will be empty (base uses IncludeVariants which requests Topology:single).
	// The sample side uses CompareVariants which requests Topology:ha.
	vcHA := createVariantCombination(t, dbc, []string{"Platform:aws", "Topology:ha"})

	baseJob := createProwJobWithVC(t, dbc, "periodic-empty-base-lookup-base", baseRelease, vcHA)
	sampleJob := createProwJobWithVC(t, dbc, "periodic-empty-base-lookup-sample", sampleRelease, vcHA)

	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] empty base lookup test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-empty-base-lookup")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:empty-base-lookup", "Storage", []string{"PVC"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// Base data exists under ha, but the base-side filter will request "single"
	// which matches nothing. This data is unreachable via the base filter.
	createCumulativeSummary(t, dbc, baseLookupStart, baseRelease, test.ID, baseJob.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, baseRelease, test.ID, baseJob.ID, suite.ID, 100, 90, 0)

	// Sample data under ha, reachable via the sample-side CompareVariants filter.
	createCumulativeSummary(t, dbc, sampleLookupStart, sampleRelease, test.ID, sampleJob.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, sampleRelease, test.ID, sampleJob.ID, suite.ID, 100, 85, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := reqopts.RequestOptions{
		ReleaseOptions: reqopts.ReleaseOptions{BaseRelease: reqopts.Release{
			Name:  baseRelease,
			Start: time.Date(2024, 5, 15, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
		}, SampleRelease: reqopts.Release{
			Name:  sampleRelease,
			Start: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC),
		}},
		AnalysisOptions: reqopts.AnalysisOptions{VariantOption: reqopts.Variants{
			DBGroupBy:     sets.New[string]("Platform", "Topology"),
			ColumnGroupBy: sets.New[string]("Platform"),
			// Base side uses Topology:single (no matching VCs exist)
			IncludeVariants: map[string][]string{
				"Platform": {"aws"},
				"Topology": {"single"},
			},
			// Cross-compare overrides sample side to Topology:ha (matches vcHA)
			VariantCrossCompare: []string{"Topology"},
			CompareVariants:     map[string][]string{"Topology": {"ha"}},
		}, AdvancedOption: reqopts.Advanced{
			MinimumFailure: 1,
			Confidence:     95,
		}},
	}

	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateReport(context.Background())
	require.Empty(t, errs)

	// The sample side should produce results even though the base lookup is empty.
	// With the old || guard this returned zero rows; with && it correctly returns
	// sample data and the report shows MissingBasis.
	row := findReportRow(t, report, "Storage")
	col := findReportColumn(t, row, map[string]string{"Platform": "aws"})
	assert.Equal(t, crtest.MissingBasis, col.Status,
		"base has no matching variant combinations, so should be MissingBasis")
}

func TestGenerateReport_GABasePath(t *testing.T) {
	dbc := crTestDB(t)
	baseRelease := "4.15"
	sampleRelease := "4.16"

	gaCivil := civil.Date{Year: 2024, Month: 3, Day: 1}
	createReleaseDefinition(t, dbc, baseRelease, &gaCivil)

	gaEnd := utils.GAWindowEnd(gaCivil)
	windowDays := 30
	gaStart := gaCivil.AddDays(-windowDays)

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	baseJob := createProwJobWithVC(t, dbc, "periodic-ga-base-report", baseRelease, vc)
	sampleJob := createProwJobWithVC(t, dbc, "periodic-ga-sample-report", sampleRelease, vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] GA report test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-ga-report")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:ga-report", "Storage", []string{"PVC"})

	// GA raw data for base: 100 runs, 90 passes, 0 flakes
	createGARawData(t, dbc, baseRelease, windowDays, test.ID, baseJob.ID, suite.ID, 100, 90, 0)

	// Sample: cumulative data, 100 runs, 90 success
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}
	createCumulativeSummary(t, dbc, sampleLookupStart, sampleRelease, test.ID, sampleJob.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, sampleRelease, test.ID, sampleJob.ID, suite.ID, 100, 90, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := reqopts.RequestOptions{
		ReleaseOptions: reqopts.ReleaseOptions{BaseRelease: reqopts.Release{
			Name:  baseRelease,
			Start: gaStart.In(time.UTC),
			End:   gaEnd.AddDays(-1).In(time.UTC),
		}, SampleRelease: reqopts.Release{
			Name:  sampleRelease,
			Start: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC),
		}},
		AnalysisOptions: reqopts.AnalysisOptions{VariantOption: reqopts.Variants{
			DBGroupBy:       sets.New[string]("Platform", "Network"),
			ColumnGroupBy:   sets.New[string]("Platform"),
			IncludeVariants: map[string][]string{"Platform": {"aws"}, "Network": {"ovn"}},
		}, AdvancedOption: reqopts.Advanced{
			MinimumFailure: 1,
			Confidence:     95,
		}},
		ReportContentOptions: reqopts.ReportContentOptions{IncludeAllTests: true},
	}

	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateReport(context.Background())
	require.Empty(t, errs)

	row := findReportRow(t, report, "Storage")
	col := findReportColumn(t, row, map[string]string{"Platform": "aws"})
	tests := filterReportPlaceholders(col.AllTests)
	require.Len(t, tests, 1)

	// Base: GA raw data = 100 runs, 90 success
	require.NotNil(t, tests[0].BaseStats)
	assert.Equal(t, 100, tests[0].BaseStats.Total())
	assert.Equal(t, 90, tests[0].BaseStats.SuccessCount)
	// Sample: cumulative data = 100 runs, 90 success
	assert.Equal(t, 100, tests[0].SampleStats.Total())
	assert.Equal(t, 90, tests[0].SampleStats.SuccessCount)
}

func TestGenerateReport_LifecycleFilter(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-lc-report", release, vc)
	test := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] lifecycle report test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-lc-report")
	createTestOwnership(t, dbc, test.ID, &suite.ID, "openshift-tests:lc-report", "Storage", []string{"PVC"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// Blocking: base 60 runs/55 success, sample 50 runs/45 success
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 0, 0, 0, withLifecycle("blocking"))
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 60, 55, 0, withLifecycle("blocking"))
	createCumulativeSummary(t, dbc, sampleLookupStart, release, test.ID, job.ID, suite.ID, 60, 55, 0, withLifecycle("blocking"))
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, test.ID, job.ID, suite.ID, 110, 100, 0, withLifecycle("blocking"))

	// Informing: base 40 runs/35 success, sample 30 runs/25 success
	createCumulativeSummary(t, dbc, baseLookupStart, release, test.ID, job.ID, suite.ID, 0, 0, 0, withLifecycle("informing"))
	createCumulativeSummary(t, dbc, baseLookupEnd, release, test.ID, job.ID, suite.ID, 40, 35, 0, withLifecycle("informing"))
	createCumulativeSummary(t, dbc, sampleLookupStart, release, test.ID, job.ID, suite.ID, 40, 35, 0, withLifecycle("informing"))
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, test.ID, job.ID, suite.ID, 70, 60, 0, withLifecycle("informing"))

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.AdvancedOption.Confidence = 95
	opts.IncludeAllTests = true
	opts.Lifecycles = []string{"blocking"}
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateReport(context.Background())
	require.Empty(t, errs)

	row := findReportRow(t, report, "Storage")
	col := findReportColumn(t, row, map[string]string{"Platform": "aws"})
	tests := filterReportPlaceholders(col.AllTests)
	require.Len(t, tests, 1)

	// Sample: only blocking data = 50 runs, 45 success
	assert.Equal(t, 50, tests[0].SampleStats.Total())
	assert.Equal(t, 45, tests[0].SampleStats.SuccessCount)
	// Base: includes all lifecycles = blocking (60) + informing (40) = 100 runs, 90 success
	require.NotNil(t, tests[0].BaseStats)
	assert.Equal(t, 100, tests[0].BaseStats.Total())
	assert.Equal(t, 90, tests[0].BaseStats.SuccessCount)
}

func TestGenerateReport_MinimumFailureThreshold(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.16"

	vc := createVariantCombination(t, dbc, []string{"Platform:aws", "Network:ovn"})
	job := createProwJobWithVC(t, dbc, "periodic-e2e-aws-mf-report", release, vc)

	testHigh := intutil.CreateTest(t, dbc, "openshift-tests:[sig-storage] high failure report test")
	testLow := intutil.CreateTest(t, dbc, "openshift-tests:[sig-network] low failure report test")
	testReverse := intutil.CreateTest(t, dbc, "openshift-tests:[sig-compute] reverse-direction report test")
	testBothBelow := intutil.CreateTest(t, dbc, "openshift-tests:[sig-etcd] both-below-threshold report test")
	suite := intutil.CreateSuite(t, dbc, "openshift-tests-mf-report")

	createTestOwnership(t, dbc, testHigh.ID, &suite.ID, "openshift-tests:high-fail", "Storage", []string{"PVC"})
	createTestOwnership(t, dbc, testLow.ID, &suite.ID, "openshift-tests:low-fail", "Networking", []string{"Services"})
	createTestOwnership(t, dbc, testReverse.ID, &suite.ID, "openshift-tests:reverse-fail", "Compute", []string{"Nodes"})
	createTestOwnership(t, dbc, testBothBelow.ID, &suite.ID, "openshift-tests:both-below-fail", "Etcd", []string{"Quorum"})

	baseLookupStart := civil.Date{Year: 2024, Month: 5, Day: 14}
	baseLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 1}
	sampleLookupStart := civil.Date{Year: 2024, Month: 5, Day: 31}
	sampleLookupEnd := civil.Date{Year: 2024, Month: 6, Day: 14}

	// testHigh: base 200 runs/190 success (95%), sample 200 runs/140 success (70%)
	createCumulativeSummary(t, dbc, baseLookupStart, release, testHigh.ID, job.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, testHigh.ID, job.ID, suite.ID, 200, 190, 0)
	createCumulativeSummary(t, dbc, sampleLookupStart, release, testHigh.ID, job.ID, suite.ID, 200, 190, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, testHigh.ID, job.ID, suite.ID, 400, 330, 0)

	// testLow: base 100 runs/95 success (95%), sample 100 runs/98 success → 2 failures < MinimumFailure
	createCumulativeSummary(t, dbc, baseLookupStart, release, testLow.ID, job.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, testLow.ID, job.ID, suite.ID, 100, 95, 0)
	createCumulativeSummary(t, dbc, sampleLookupStart, release, testLow.ID, job.ID, suite.ID, 100, 95, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, testLow.ID, job.ID, suite.ID, 200, 193, 0)

	// testReverse: base 100 runs/98 success → 2 failures < MinimumFailure=3 (below threshold),
	// sample 100 runs/40 success → 60 failures >= MinimumFailure=3 (above threshold). This is the
	// mirror image of testLow: it exercises belowThresholdRescueBranchTemplate's LEFT JOIN on
	// the base side, rescuing the below-threshold base row because sample is at/above threshold.
	createCumulativeSummary(t, dbc, baseLookupStart, release, testReverse.ID, job.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, testReverse.ID, job.ID, suite.ID, 100, 98, 0)
	createCumulativeSummary(t, dbc, sampleLookupStart, release, testReverse.ID, job.ID, suite.ID, 100, 98, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, testReverse.ID, job.ID, suite.ID, 200, 138, 0)

	// testBothBelow: base 100 runs/99 success → 1 failure < MinimumFailure=3, sample 100 runs/98
	// success → 2 failures < MinimumFailure=3. Both sides are below threshold, so
	// failureBranch doesn't match and belowThresholdRescueBranchTemplate's LEFT JOIN finds a
	// matching row that's also below threshold, so neither branch matches on either side.
	createCumulativeSummary(t, dbc, baseLookupStart, release, testBothBelow.ID, job.ID, suite.ID, 0, 0, 0)
	createCumulativeSummary(t, dbc, baseLookupEnd, release, testBothBelow.ID, job.ID, suite.ID, 100, 99, 0)
	createCumulativeSummary(t, dbc, sampleLookupStart, release, testBothBelow.ID, job.ID, suite.ID, 100, 99, 0)
	createCumulativeSummary(t, dbc, sampleLookupEnd, release, testBothBelow.ID, job.ID, suite.ID, 200, 197, 0)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := defaultReqOptions(release)
	opts.AdvancedOption.Confidence = 95
	opts.AdvancedOption.MinimumFailure = 3
	opts.VariantOption.IncludeVariants = map[string][]string{
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}

	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateReport(context.Background())
	require.Empty(t, errs)

	// testHigh: 60 failures >= MinimumFailure=3, should be flagged as regression
	storageRow := findReportRow(t, report, "Storage")
	storageCol := findReportColumn(t, storageRow, map[string]string{"Platform": "aws"})
	assert.Equal(t, crtest.ExtremeRegression, storageCol.Status, "test with 60 failures should be extreme regression")
	require.NotEmpty(t, storageCol.RegressedTests)

	// testLow: 2 failures < MinimumFailure=3, should be NotSignificant (not MissingSample).
	// TRT-2883: the Go-side MinimumFailure check handles this; SQL must not drop the row.
	networkRow := findReportRow(t, report, "Networking")
	networkCol := findReportColumn(t, networkRow, map[string]string{"Platform": "aws"})
	assert.Empty(t, networkCol.RegressedTests, "test below MinimumFailure should not appear as regression")
	assert.Equal(t, crtest.NotSignificant, networkCol.Status,
		"test with failures below MinimumFailure should be NotSignificant, not MissingSample")

	// testReverse: base below MinimumFailure, sample above it. Go's MinimumFailure check only
	// looks at the sample side, so this should proceed to full Fisher exact analysis using the
	// real (non-placeholder) base stats brought in by belowThresholdRescueBranchTemplate's
	// LEFT JOIN on the base side.
	computeRow := findReportRow(t, report, "Compute")
	computeCol := findReportColumn(t, computeRow, map[string]string{"Platform": "aws"})
	assert.Equal(t, crtest.ExtremeRegression, computeCol.Status,
		"sample above MinimumFailure with a below-threshold base should still be analyzed as a regression")
	require.NotEmpty(t, computeCol.RegressedTests)

	// testBothBelow: below MinimumFailure on both sides. belowThresholdRescueBranchTemplate's
	// LEFT JOIN finds a matching row on the other side but it's also below threshold, so
	// neither branch matches on either side and the test must not surface as a regression
	// anywhere in the report.
	etcdRow := findReportRow(t, report, "Etcd")
	etcdCol := findReportColumn(t, etcdRow, map[string]string{"Platform": "aws"})
	assert.Empty(t, etcdCol.RegressedTests, "test below MinimumFailure on both sides should not appear as a regression")
}

// --- Report helpers ---

func findReportRow(t *testing.T, report crtype.ComponentReport, component string) crtype.ReportRow {
	t.Helper()
	for _, row := range report.Rows {
		if row.Component == component {
			return row
		}
	}
	t.Fatalf("no row found for component %q in report with %d rows", component, len(report.Rows))
	return crtype.ReportRow{}
}

func findReportColumn(t *testing.T, row crtype.ReportRow, variants map[string]string) crtype.ReportColumn {
	t.Helper()
	for _, col := range row.Columns {
		if maps.Equal(col.Variants, variants) {
			return col
		}
	}
	t.Fatalf("no column found for variants %v in row %q with %d columns", variants, row.Component, len(row.Columns))
	return crtype.ReportColumn{}
}

func filterReportPlaceholders(allTests []crtype.ReportTestSummary) []crtype.ReportTestSummary {
	var actual []crtype.ReportTestSummary
	for _, ts := range allTests {
		if !isPlaceholderKey(ts.TestID) {
			actual = append(actual, ts)
		}
	}
	return actual
}

// --- Spot-check tests ---

// seedSpotCheckData creates the fixtures for spot-check integration tests:
//   - Two spot-check jobs with Component/Capability variants
//   - The [sig-sippy] openshift-tests should work synthetic test
//   - Job runs with pass/fail results
func seedSpotCheckData(t *testing.T, dbc *db.DB) spotCheckSeed {
	t.Helper()
	release := "4.17"

	// Variant combinations for spot-check jobs
	vcEtcd := createVariantCombination(t, dbc, []string{
		"Platform:aws", "Network:ovn", "Component:Etcd", "Capability:Scaling",
		"JobTier:spotcheck-30d",
	})
	vcCPU := createVariantCombination(t, dbc, []string{
		"Platform:aws", "Network:ovn", "Component:Node / Kubelet", "Capability:CPU Partitioning",
		"JobTier:spotcheck-30d",
	})

	// Spot-check prow jobs
	jobEtcd := createProwJobWithVC(t, dbc, "periodic-ci-etcd-scaling-spot-check", release, vcEtcd)
	jobCPU := createProwJobWithVC(t, dbc, "periodic-ci-cpu-partitioning-spot-check", release, vcCPU)

	// The synthetic test created by sippy on import
	syntheticTest := intutil.CreateTest(t, dbc, "[sig-sippy] openshift-tests should work")

	now := time.Now().UTC()

	// Etcd job: 1 pass and 1 fail in the window = healthy (any pass = healthy)
	etcdRun1 := intutil.CreateProwJobRun(t, dbc, jobEtcd.ID, release,
		now.Add(-10*24*time.Hour), true, "S", intutil.WithURL("https://prow.ci/etcd-run-1"))
	createProwJobRunTest(t, dbc, etcdRun1.ID, jobEtcd.ID, syntheticTest.ID, nil,
		1, release, etcdRun1.Timestamp) // status 1 = pass

	etcdRun2 := intutil.CreateProwJobRun(t, dbc, jobEtcd.ID, release,
		now.Add(-5*24*time.Hour), false, "F", intutil.WithURL("https://prow.ci/etcd-run-2"))
	createProwJobRunTest(t, dbc, etcdRun2.ID, jobEtcd.ID, syntheticTest.ID, nil,
		12, release, etcdRun2.Timestamp) // status 12 = fail

	// CPU partitioning job: 3 failures, 0 passes = ExtremeRegression
	for i := range 3 {
		cpuRun := intutil.CreateProwJobRun(t, dbc, jobCPU.ID, release,
			now.Add(time.Duration(-(20-i*5))*24*time.Hour), false, "F",
			intutil.WithURL(fmt.Sprintf("https://prow.ci/cpu-run-%d", i+1)))
		createProwJobRunTest(t, dbc, cpuRun.ID, jobCPU.ID, syntheticTest.ID, nil,
			12, release, cpuRun.Timestamp) // status 12 = fail
	}

	return spotCheckSeed{
		release:       release,
		vcEtcd:        vcEtcd,
		vcCPU:         vcCPU,
		jobEtcd:       jobEtcd,
		jobCPU:        jobCPU,
		syntheticTest: syntheticTest,
	}
}

type spotCheckSeed struct {
	release       string
	vcEtcd        models.VariantCombination
	vcCPU         models.VariantCombination
	jobEtcd       models.ProwJob
	jobCPU        models.ProwJob
	syntheticTest models.Test
}

func spotCheckReqOptions(release string) reqopts.RequestOptions {
	now := time.Now().UTC()
	return reqopts.RequestOptions{
		ReleaseOptions: reqopts.ReleaseOptions{SampleRelease: reqopts.Release{
			Name:  release,
			Start: now.Add(-30 * 24 * time.Hour),
			End:   now.Add(24 * time.Hour), // buffer for test timing
		}},
		AnalysisOptions: reqopts.AnalysisOptions{VariantOption: reqopts.Variants{
			DBGroupBy: sets.New[string]("Platform", "Network"),
		}},
	}
}

func TestQuerySpotCheckTestStatus(t *testing.T) {
	dbc := crTestDB(t)
	seed := seedSpotCheckData(t, dbc)
	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := spotCheckReqOptions(seed.release)

	includeVariants := map[string][]string{
		"JobTier": {"spotcheck-30d"},
	}

	result, err := provider.QuerySpotCheckTestStatus(
		context.Background(), opts, "spotcheck-30d", includeVariants,
		opts.SampleRelease.Start, opts.SampleRelease.End)
	require.NoError(t, err)
	require.NotEmpty(t, result, "expected spot-check results")

	// Find the etcd and cpu-partitioning results
	var etcdStatus, cpuStatus *crstatus.TestStatus
	for _, ts := range result {
		switch ts.Component {
		case "Etcd":
			etcdStatus = &ts
		case "Node / Kubelet":
			cpuStatus = &ts
		}
	}

	// Etcd: 1 pass + 1 fail = 2 total, 1 success
	require.NotNil(t, etcdStatus, "expected Etcd spot-check result")
	assert.Equal(t, 2, etcdStatus.TotalCount, "etcd total runs")
	assert.Equal(t, 1, etcdStatus.SuccessCount, "etcd successes")
	assert.Equal(t, "Etcd", etcdStatus.Component)
	assert.Equal(t, []string{"Scaling"}, etcdStatus.Capabilities)

	// CPU partitioning: 3 fails, 0 passes
	require.NotNil(t, cpuStatus, "expected CPU Partitioning spot-check result")
	assert.Equal(t, 3, cpuStatus.TotalCount, "cpu total runs")
	assert.Equal(t, 0, cpuStatus.SuccessCount, "cpu successes")
	assert.Equal(t, "Node / Kubelet", cpuStatus.Component)
	assert.Equal(t, []string{"CPU Partitioning"}, cpuStatus.Capabilities)
}

func TestQuerySpotCheckTestStatus_VariantFilter(t *testing.T) {
	dbc := crTestDB(t)
	seed := seedSpotCheckData(t, dbc)
	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := spotCheckReqOptions(seed.release)

	// Filter for a JobTier that doesn't match any spot-check jobs
	includeVariants := map[string][]string{
		"JobTier": {"periodic-7d"},
	}

	result, err := provider.QuerySpotCheckTestStatus(
		context.Background(), opts, "spotcheck-30d", includeVariants,
		opts.SampleRelease.Start, opts.SampleRelease.End)
	require.NoError(t, err)
	assert.Empty(t, result, "non-matching variant filter should return no results")
}

func TestQuerySpotCheckTestDetails(t *testing.T) {
	dbc := crTestDB(t)
	seed := seedSpotCheckData(t, dbc)
	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := spotCheckReqOptions(seed.release)

	includeVariants := map[string][]string{
		"JobTier": {"spotcheck-30d"},
	}

	t.Run("passing job shows individual runs", func(t *testing.T) {
		etcdTestID := crtest.SpotCheckTestID("spotcheck-30d", "Etcd", "Scaling")
		requestedVariants := map[string]string{
			"Platform": "aws",
			"Network":  "ovn",
		}

		result, err := provider.QuerySpotCheckTestDetails(
			context.Background(), opts, etcdTestID, includeVariants,
			requestedVariants,
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.NoError(t, err)
		require.NotEmpty(t, result, "expected detail rows for etcd spot-check")

		// Count total job runs across all normalized job names
		totalRuns := 0
		for _, summaries := range result {
			for _, summary := range summaries {
				totalRuns += len(summary.JobRuns)
				assert.Equal(t, etcdTestID, summary.TestKey.TestID)
			}
		}
		assert.Equal(t, 2, totalRuns, "etcd should have 2 job runs (1 pass + 1 fail)")
	})

	t.Run("failing job shows all failed runs", func(t *testing.T) {
		cpuTestID := crtest.SpotCheckTestID("spotcheck-30d", "Node / Kubelet", "CPU Partitioning")
		requestedVariants := map[string]string{
			"Platform": "aws",
			"Network":  "ovn",
		}

		result, err := provider.QuerySpotCheckTestDetails(
			context.Background(), opts, cpuTestID, includeVariants,
			requestedVariants,
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.NoError(t, err)
		require.NotEmpty(t, result, "expected detail rows for cpu spot-check")

		totalRuns := 0
		for _, summaries := range result {
			for _, summary := range summaries {
				totalRuns += len(summary.JobRuns)
				assert.Equal(t, cpuTestID, summary.TestKey.TestID)
				for _, run := range summary.JobRuns {
					assert.Equal(t, 0, run.SuccessCount, "all cpu runs should be failures")
				}
			}
		}
		assert.Equal(t, 3, totalRuns, "cpu should have 3 failed job runs")
	})
}

func TestQuerySpotCheckTestStatus_MultiJobAggregation(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.17"

	// Two jobs with the same Component:Etcd + Capability:Scaling variants
	vc1 := createVariantCombination(t, dbc, []string{
		"Platform:aws", "Network:ovn", "Component:Etcd", "Capability:Scaling",
		"JobTier:spotcheck-30d",
	})
	vc2 := createVariantCombination(t, dbc, []string{
		"Platform:aws", "Network:sdn", "Component:Etcd", "Capability:Scaling",
		"JobTier:spotcheck-30d",
	})

	job1 := createProwJobWithVC(t, dbc, "periodic-ci-etcd-scaling-aws-ovn", release, vc1)
	job2 := createProwJobWithVC(t, dbc, "periodic-ci-etcd-scaling-aws-sdn", release, vc2)

	syntheticTest := intutil.CreateTest(t, dbc, "[sig-sippy] openshift-tests should work")

	now := time.Now().UTC()

	// Job 1: 2 passes
	for i := range 2 {
		run := intutil.CreateProwJobRun(t, dbc, job1.ID, release,
			now.Add(time.Duration(-(10-i*3))*24*time.Hour), true, "S",
			intutil.WithURL(fmt.Sprintf("https://prow.ci/etcd-ovn-run-%d", i+1)))
		createProwJobRunTest(t, dbc, run.ID, job1.ID, syntheticTest.ID, nil, 1, release, run.Timestamp)
	}

	// Job 2: 1 pass, 1 fail
	run2a := intutil.CreateProwJobRun(t, dbc, job2.ID, release,
		now.Add(-8*24*time.Hour), true, "S",
		intutil.WithURL("https://prow.ci/etcd-sdn-run-1"))
	createProwJobRunTest(t, dbc, run2a.ID, job2.ID, syntheticTest.ID, nil, 1, release, run2a.Timestamp)

	run2b := intutil.CreateProwJobRun(t, dbc, job2.ID, release,
		now.Add(-3*24*time.Hour), false, "F",
		intutil.WithURL("https://prow.ci/etcd-sdn-run-2"))
	createProwJobRunTest(t, dbc, run2b.ID, job2.ID, syntheticTest.ID, nil, 12, release, run2b.Timestamp)

	provider := postgres.NewPostgresProvider(dbc, nil)
	opts := spotCheckReqOptions(release)
	includeVariants := map[string][]string{
		"JobTier": {"spotcheck-30d"},
	}

	t.Run("status aggregates across jobs", func(t *testing.T) {
		result, err := provider.QuerySpotCheckTestStatus(
			context.Background(), opts, "spotcheck-30d", includeVariants,
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.NoError(t, err)

		// Both jobs share Component:Etcd + Capability:Scaling, so they should aggregate.
		// DBGroupBy is Platform+Network, and the jobs differ on Network (ovn vs sdn),
		// so we expect two groups.
		var etcdOvn, etcdSdn *crstatus.TestStatus
		for _, ts := range result {
			if ts.Component != "Etcd" {
				continue
			}
			switch ts.Variants["Network"] {
			case "ovn":
				etcdOvn = &ts
			case "sdn":
				etcdSdn = &ts
			}
		}

		require.NotNil(t, etcdOvn, "expected Etcd/ovn spot-check result")
		assert.Equal(t, 2, etcdOvn.TotalCount, "job1 had 2 runs")
		assert.Equal(t, 2, etcdOvn.SuccessCount, "job1 had 2 passes")

		require.NotNil(t, etcdSdn, "expected Etcd/sdn spot-check result")
		assert.Equal(t, 2, etcdSdn.TotalCount, "job2 had 2 runs")
		assert.Equal(t, 1, etcdSdn.SuccessCount, "job2 had 1 pass")
	})

	t.Run("status aggregates when DBGroupBy collapses variant differences", func(t *testing.T) {
		// Group by Platform only (not Network), so both jobs collapse into one group
		collapsedOpts := spotCheckReqOptions(release)
		collapsedOpts.VariantOption.DBGroupBy = sets.New[string]("Platform")

		result, err := provider.QuerySpotCheckTestStatus(
			context.Background(), collapsedOpts, "spotcheck-30d", includeVariants,
			collapsedOpts.SampleRelease.Start, collapsedOpts.SampleRelease.End)
		require.NoError(t, err)

		var etcdAWS *crstatus.TestStatus
		for _, ts := range result {
			if ts.Component == "Etcd" {
				etcdAWS = &ts
			}
		}

		require.NotNil(t, etcdAWS, "expected single collapsed Etcd result")
		assert.Equal(t, 4, etcdAWS.TotalCount, "both jobs should aggregate: 2 + 2")
		assert.Equal(t, 3, etcdAWS.SuccessCount, "passes should aggregate: 2 + 1")
	})

	t.Run("details shows runs from both jobs separately", func(t *testing.T) {
		etcdTestID := crtest.SpotCheckTestID("spotcheck-30d", "Etcd", "Scaling")

		result, err := provider.QuerySpotCheckTestDetails(
			context.Background(), opts, etcdTestID, includeVariants,
			map[string]string{},
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.NoError(t, err)
		require.NotEmpty(t, result)

		// Each job gets its own normalized name as a key in the result map
		totalRuns := 0
		jobNames := sets.New[string]()
		for jobName, summaries := range result {
			jobNames.Insert(jobName)
			for _, summary := range summaries {
				totalRuns += len(summary.JobRuns)
			}
		}

		assert.Equal(t, 4, totalRuns, "should see all 4 runs across both jobs")
		assert.Equal(t, 2, jobNames.Len(), "should have 2 distinct normalized job names")
	})
}

func TestSpotCheckEndToEnd(t *testing.T) {
	dbc := crTestDB(t)
	seed := seedSpotCheckData(t, dbc)
	provider := postgres.NewPostgresProvider(dbc, nil)

	now := time.Now().UTC()
	sampleStart := now.Add(-30 * 24 * time.Hour)
	sampleEnd := now.Add(24 * time.Hour)

	opts := reqopts.RequestOptions{
		ReleaseOptions: reqopts.ReleaseOptions{SampleRelease: reqopts.Release{
			Name:  seed.release,
			Start: sampleStart,
			End:   sampleEnd,
		}, BaseRelease: reqopts.Release{
			Name:  seed.release,
			Start: sampleStart.Add(-30 * 24 * time.Hour),
			End:   sampleStart,
		}},
		AnalysisOptions: reqopts.AnalysisOptions{VariantOption: reqopts.Variants{
			DBGroupBy:     sets.New[string]("Platform", "Network"),
			ColumnGroupBy: sets.New[string]("Platform"),
		}, AdvancedOption: reqopts.Advanced{
			MinimumFailure: 1,
			Confidence:     95,
		}},
		JobRunOptions: reqopts.JobRunOptions{SpotCheckJobSamples: []reqopts.SpotCheckJobSampleOpts{
			{
				Name:            "spotcheck-30d",
				Release:         reqopts.Release{Start: sampleStart, End: sampleEnd},
				IncludeVariants: map[string][]string{"JobTier": {"spotcheck-30d"}},
			},
		}},
	}

	report, errs := componentreadiness.GetComponentReport(
		context.Background(), provider, dbc, opts, "")
	require.Empty(t, errs, "GetComponentReport should not return errors")

	// Find spot-check rows in the report
	var etcdRow, cpuRow *crtype.ReportRow
	for i := range report.Rows {
		if report.Rows[i].Component == "Etcd" {
			etcdRow = &report.Rows[i]
		}
		if report.Rows[i].Component == "Node / Kubelet" {
			cpuRow = &report.Rows[i]
		}
	}

	// Etcd had a pass, so it should be NotSignificant (green)
	require.NotNil(t, etcdRow, "expected Etcd row in report")
	foundEtcdSpotCheck := false
	for _, col := range etcdRow.Columns {
		if col.Status == crtest.NotSignificant {
			foundEtcdSpotCheck = true
		}
	}
	assert.True(t, foundEtcdSpotCheck, "Etcd spot-check should show NotSignificant (passed)")

	// CPU partitioning had 3 failures, so it should be ExtremeRegression (red)
	require.NotNil(t, cpuRow, "expected Node / Kubelet row in report")
	foundCPURegression := false
	for _, col := range cpuRow.Columns {
		if col.Status == crtest.ExtremeRegression {
			foundCPURegression = true
		}
	}
	assert.True(t, foundCPURegression, "CPU Partitioning spot-check should show ExtremeRegression (3 failures)")
}

func TestQuerySpotCheckTestStatus_TestFilters(t *testing.T) {
	dbc := crTestDB(t)
	seed := seedSpotCheckData(t, dbc)
	provider := postgres.NewPostgresProvider(dbc, nil)
	includeVariants := map[string][]string{"JobTier": {"spotcheck-30d"}}

	componentsFor := func(opts reqopts.RequestOptions) []string {
		result, err := provider.QuerySpotCheckTestStatus(
			context.Background(), opts, "spotcheck-30d", includeVariants,
			opts.SampleRelease.Start, opts.SampleRelease.End)
		require.NoError(t, err)
		var components []string
		for _, ts := range result {
			components = append(components, ts.Component)
		}
		return components
	}

	t.Run("capability filter", func(t *testing.T) {
		opts := spotCheckReqOptions(seed.release)
		opts.Capabilities = []string{"Scaling"}
		assert.Equal(t, []string{"Etcd"}, componentsFor(opts))
	})

	t.Run("exact test ID", func(t *testing.T) {
		opts := spotCheckReqOptions(seed.release)
		opts.TestIDOptions = []reqopts.TestIdentification{
			{TestID: crtest.SpotCheckTestID("spotcheck-30d", "Node / Kubelet", "CPU Partitioning")},
		}
		assert.Equal(t, []string{"Node / Kubelet"}, componentsFor(opts))
	})

	t.Run("no filter returns every spot-check group", func(t *testing.T) {
		assert.ElementsMatch(t, []string{"Etcd", "Node / Kubelet"}, componentsFor(spotCheckReqOptions(seed.release)))
	})
}

// seedSpotCheckPlatformData creates one spot-check group (Etcd / Scaling) on two platforms:
// aws has a single pass and gcp has three failures.
func seedSpotCheckPlatformData(t *testing.T, dbc *db.DB) string {
	t.Helper()
	release := "4.17"
	syntheticTest := intutil.CreateTest(t, dbc, "[sig-sippy] openshift-tests should work")
	now := time.Now().UTC()

	for _, platform := range []string{"aws", "gcp"} {
		vc := createVariantCombination(t, dbc, []string{
			"Platform:" + platform, "Network:ovn", "Component:Etcd", "Capability:Scaling",
			"JobTier:spotcheck-30d",
		})
		job := createProwJobWithVC(t, dbc, "periodic-ci-etcd-scaling-spot-check-"+platform, release, vc)
		runs := 3
		status := 12 // fail
		if platform == "aws" {
			runs, status = 1, 1 // pass
		}
		for i := range runs {
			run := intutil.CreateProwJobRun(t, dbc, job.ID, release,
				now.Add(time.Duration(-(10+i))*24*time.Hour), status == 1, "S",
				intutil.WithURL(fmt.Sprintf("https://prow.ci/etcd-%s-%d", platform, i)))
			createProwJobRunTest(t, dbc, run.ID, job.ID, syntheticTest.ID, nil, status, release, run.Timestamp)
		}
	}
	return release
}

// A cross-compare view holds base-side values in IncludeVariants and sample-side values in CompareVariants,
// and spot-check results belong to the sample side.
func TestQuerySpotCheck_CrossCompareUsesSampleSideVariants(t *testing.T) {
	dbc := crTestDB(t)
	release := seedSpotCheckPlatformData(t, dbc)
	provider := postgres.NewPostgresProvider(dbc, nil)
	includeVariants := map[string][]string{"JobTier": {"spotcheck-30d"}}

	opts := spotCheckReqOptions(release)
	opts.VariantOption.IncludeVariants = map[string][]string{"Platform": {"aws"}} // base side
	opts.VariantOption.CompareVariants = map[string][]string{"Platform": {"gcp"}} // sample side
	opts.VariantOption.VariantCrossCompare = []string{"Platform"}

	t.Run("status", func(t *testing.T) {
		result, err := provider.QuerySpotCheckTestStatus(context.Background(), opts, "spotcheck-30d",
			includeVariants, opts.SampleRelease.Start, opts.SampleRelease.End)
		require.NoError(t, err)
		require.Len(t, result, 1)
		for _, ts := range result {
			assert.Equal(t, "gcp", ts.Variants["Platform"])
			assert.Equal(t, 3, ts.TotalCount, "gcp runs")
			assert.Equal(t, 0, ts.SuccessCount, "gcp successes")
		}
	})

	t.Run("details for the sample-side environment", func(t *testing.T) {
		result, err := provider.QuerySpotCheckTestDetails(context.Background(), opts,
			crtest.SpotCheckTestID("spotcheck-30d", "Etcd", "Scaling"), includeVariants,
			map[string]string{"Platform": "gcp"}, opts.SampleRelease.Start, opts.SampleRelease.End)
		require.NoError(t, err)
		runs := 0
		for _, summaries := range result {
			for _, summary := range summaries {
				runs += len(summary.JobRuns)
			}
		}
		assert.Equal(t, 3, runs, "gcp runs")
	})
}

// A sample may restrict environments as well as select a tier. Those restrictions must narrow the request's
// environment filter, not replace it.
func TestQuerySpotCheck_SampleVariantsNarrowRequest(t *testing.T) {
	dbc := crTestDB(t)
	release := seedSpotCheckPlatformData(t, dbc)
	provider := postgres.NewPostgresProvider(dbc, nil)

	platformsFor := func(requestPlatforms, samplePlatforms []string) []string {
		opts := spotCheckReqOptions(release)
		opts.VariantOption.IncludeVariants = map[string][]string{"Platform": requestPlatforms}
		sampleVariants := map[string][]string{"JobTier": {"spotcheck-30d"}, "Platform": samplePlatforms}
		result, err := provider.QuerySpotCheckTestStatus(context.Background(), opts, "spotcheck-30d",
			sampleVariants, opts.SampleRelease.Start, opts.SampleRelease.End)
		require.NoError(t, err)
		var platforms []string
		for _, ts := range result {
			platforms = append(platforms, ts.Variants["Platform"])
		}
		return platforms
	}

	t.Run("conflicting sample platform does not replace the request's", func(t *testing.T) {
		assert.Empty(t, platformsFor([]string{"gcp"}, []string{"aws"}))
	})
	t.Run("overlapping platforms are intersected", func(t *testing.T) {
		assert.Equal(t, []string{"aws"}, platformsFor([]string{"aws", "gcp"}, []string{"aws"}))
	})
	t.Run("matching platform is kept", func(t *testing.T) {
		assert.Equal(t, []string{"gcp"}, platformsFor([]string{"gcp"}, []string{"gcp"}))
	})
}

// --- Helpers ---

func isPlaceholderKey(testID string) bool {
	return len(testID) > 5 && testID[:5] == "grid:"
}

func filterPlaceholders(result map[string]crstatus.TestStatus) []crstatus.TestStatus {
	var nonPlaceholder []crstatus.TestStatus
	for _, ts := range result {
		if !isPlaceholderKey(ts.TestID) {
			nonPlaceholder = append(nonPlaceholder, ts)
		}
	}
	return nonPlaceholder
}

// A drilldown link that drops its view must still query the tier named in the spot-check test ID.
func TestSpotCheckDrilldownNonDefaultTierWithoutView(t *testing.T) {
	dbc := crTestDB(t)
	release := "4.17"
	vc := createVariantCombination(t, dbc, []string{
		"Platform:aws", "Network:ovn", "Component:Etcd", "Capability:Scaling", "JobTier:spotcheck-7d",
	})
	job := createProwJobWithVC(t, dbc, "periodic-ci-etcd-scaling-weekly-spot-check", release, vc)
	syntheticTest := intutil.CreateTest(t, dbc, "[sig-sippy] openshift-tests should work")
	now := time.Now().UTC()
	for i := range 2 {
		run := intutil.CreateProwJobRun(t, dbc, job.ID, release, now.Add(time.Duration(-(i+1))*24*time.Hour), false, "F",
			intutil.WithURL(fmt.Sprintf("https://prow.ci/weekly-etcd-run-%d", i+1)))
		createProwJobRunTest(t, dbc, run.ID, job.ID, syntheticTest.ID, nil, 12, release, run.Timestamp)
	}

	releases := []v1.Release{
		{Release: "4.16", GADate: util.CivilDatePtr(2024, time.June, 27)},
		{Release: release},
	}
	allJobVariants := crtest.JobVariants{Variants: map[string][]string{
		"Platform": {"aws"}, "Network": {"ovn"}, "JobTier": {"spotcheck-7d"},
	}}
	views := []crview.View{{
		Name:          "weekly-spot-check",
		BaseRelease:   reqopts.RelativeRelease{Release: reqopts.Release{Name: "4.16"}, RelativeStart: "ga-30d", RelativeEnd: "ga"},
		SampleRelease: reqopts.RelativeRelease{Release: reqopts.Release{Name: release}, RelativeStart: "now-7d", RelativeEnd: "now"},
		VariantOptions: reqopts.Variants{
			ColumnGroupBy: sets.New[string]("Platform"),
			DBGroupBy:     sets.New[string]("Platform", "Network"),
		},
		AdvancedOptions: reqopts.Advanced{MinimumFailure: 1, Confidence: 95},
		SpotCheckJobSamples: map[string]crview.SpotCheckJobSample{
			"spotcheck-7d": {RelativeStart: "now-7d", RelativeEnd: "now",
				IncludeVariants: map[string][]string{"JobTier": {"spotcheck-7d"}}},
		},
	}}
	drilldown := url.Values{
		"testId":   {crtest.SpotCheckTestID("spotcheck-7d", "Etcd", "Scaling")},
		"Platform": {"aws"},
		"Network":  {"ovn"},
	}
	withoutView := url.Values{
		"baseRelease":     {"4.16"},
		"sampleRelease":   {release},
		"baseStartTime":   {"2024-05-01T00:00:00Z"},
		"baseEndTime":     {"2024-05-31T23:59:59Z"},
		"sampleStartTime": {now.Add(-7 * 24 * time.Hour).Format(time.RFC3339)},
		"sampleEndTime":   {now.Add(time.Hour).Format(time.RFC3339)},
		"dbGroupBy":       {"Platform,Network"},
		"columnGroupBy":   {"Platform"},
		"minFail":         {"1"},
		"confidence":      {"95"},
	}

	for name, params := range map[string]url.Values{
		"configured view": {"view": {"weekly-spot-check"}},
		"no view":         withoutView,
	} {
		t.Run(name, func(t *testing.T) {
			maps.Copy(params, drilldown)
			req, err := http.NewRequest(http.MethodGet, "https://example.com/details?"+params.Encode(), nil)
			require.NoError(t, err)
			opts, _, err := utils.ParseComponentReportRequest(views, releases, req, allJobVariants, 12*time.Hour, 4*time.Hour)
			require.NoError(t, err)

			provider := postgres.NewPostgresProvider(dbc, nil)
			generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
			report, errs := generator.GenerateTestDetailsReport(context.Background())
			require.Empty(t, errs)

			require.Len(t, report.Analyses, 1)
			runs := 0
			for _, stats := range report.Analyses[0].JobStats {
				runs += len(stats.SampleJobRunStats)
			}
			assert.Equal(t, 2, runs, "both spotcheck-7d runs should be found")
			assert.Equal(t, crtest.SignificantRegression, report.Analyses[0].ReportStatus)
		})
	}
}

// Spot-check tests have no basis, so a requested basis override must not add a second analysis without one.
func TestSpotCheckDrilldownIgnoresBasisOverride(t *testing.T) {
	dbc := crTestDB(t)
	seed := seedSpotCheckData(t, dbc)
	for _, release := range []struct {
		name  string
		minor int
		ga    civil.Date
	}{
		{"4.15", 15, civil.Date{Year: 2024, Month: 2, Day: 27}},
		{"4.16", 16, civil.Date{Year: 2024, Month: 6, Day: 27}},
	} {
		ga := release.ga
		require.NoError(t, dbc.DB.Create(&models.ReleaseDefinition{
			Release: release.name, Major: 4, Minor: release.minor, GADate: &ga, Product: "OCP",
		}).Error)
		baseJob := createProwJobWithVC(t, dbc, "spotcheck-basis-"+release.name, release.name, seed.vcCPU)
		createGARawData(t, dbc, release.name, 30, seed.syntheticTest.ID, baseJob.ID, 0, 1, 1, 0)
	}

	now := time.Now().UTC()
	opts := reqopts.RequestOptions{
		ReleaseOptions: reqopts.ReleaseOptions{BaseRelease: reqopts.Release{
			Name:  "4.16",
			Start: time.Date(2024, 5, 28, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2024, 6, 27, 0, 0, 0, 0, time.UTC),
		}, SampleRelease: reqopts.Release{Name: seed.release, Start: now.Add(-30 * 24 * time.Hour), End: now.Add(24 * time.Hour)}},
		AnalysisOptions: reqopts.AnalysisOptions{VariantOption: reqopts.Variants{
			DBGroupBy:     sets.New[string]("Platform", "Network"),
			ColumnGroupBy: sets.New[string]("Platform"),
		}, AdvancedOption: reqopts.Advanced{MinimumFailure: 1, Confidence: 95, IncludeMultiReleaseAnalysis: true}},
		JobRunOptions: reqopts.JobRunOptions{SpotCheckJobSamples: []reqopts.SpotCheckJobSampleOpts{{
			Name:            "spotcheck-30d",
			Release:         reqopts.Release{Name: seed.release, Start: now.Add(-30 * 24 * time.Hour), End: now.Add(24 * time.Hour)},
			IncludeVariants: map[string][]string{"JobTier": {"spotcheck-30d"}},
		}}},
		TestOptions: reqopts.TestOptions{TestIDOptions: []reqopts.TestIdentification{{
			TestID:              crtest.SpotCheckTestID("spotcheck-30d", "Node / Kubelet", "CPU Partitioning"),
			RequestedVariants:   map[string]string{"Platform": "aws", "Network": "ovn"},
			BaseOverrideRelease: "4.15",
		}}},
	}

	provider := postgres.NewPostgresProvider(dbc, nil)
	generator := componentreadiness.NewComponentReportGenerator(provider, opts, dbc, nil, "")
	report, errs := generator.GenerateTestDetailsReport(context.Background())
	require.Empty(t, errs)

	require.Len(t, report.Analyses, 1, "a basis override must not add an analysis to a spot-check report")
	assert.Nil(t, report.Analyses[0].BaseStats)
	assert.Equal(t, crtest.ExtremeRegression, report.Analyses[0].ReportStatus)
}
