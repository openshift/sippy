package main

import (
	"context"
	"database/sql"
	stderrors "errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/civil"
	"github.com/lib/pq"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/util/sets"

	componentreadiness "github.com/openshift/sippy/pkg/api/componentreadiness"
	pgprovider "github.com/openshift/sippy/pkg/api/componentreadiness/dataprovider/postgres"
	"github.com/openshift/sippy/pkg/api/componentreadiness/utils"
	apitype "github.com/openshift/sippy/pkg/apis/api"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	"github.com/openshift/sippy/pkg/apis/cache"
	sippyv1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
	v1 "github.com/openshift/sippy/pkg/apis/sippyprocessing/v1"
	"github.com/openshift/sippy/pkg/dataloader/gateststatus"
	"github.com/openshift/sippy/pkg/db"
	"github.com/openshift/sippy/pkg/db/models"
	"github.com/openshift/sippy/pkg/db/models/jobrunscan"
	"github.com/openshift/sippy/pkg/flags"
	"github.com/openshift/sippy/pkg/sippyserver"
)

type SeedDataFlags struct {
	DBFlags *flags.PostgresFlags
	// TimeRounding must match the server's settings so the seeded sample window
	// lines up with what the report and test details query.
	TimeRounding flags.CRTimeRoundingFlags
	InitDatabase bool
}

func NewSeedDataFlags() *SeedDataFlags {
	return &SeedDataFlags{
		DBFlags:      flags.NewPostgresDatabaseFlags(),
		TimeRounding: flags.NewCRTimeRoundingFlags(),
	}
}

func (f *SeedDataFlags) BindFlags(fs *pflag.FlagSet) {
	f.DBFlags.BindFlags(fs)
	f.TimeRounding.BindFlags(fs)
	fs.BoolVar(&f.InitDatabase, "init-database", false, "Initialize the DB schema before seeding data")
}

func NewSeedDataCommand() *cobra.Command {
	f := NewSeedDataFlags()

	cmd := &cobra.Command{
		Use:   "seed-data",
		Short: "Populate test data in the database",
		Long: `Populate test data in the database for development purposes.

Creates disruption episode history and deterministic Component Readiness data covering all CR statuses
(NotSignificant, SignificantRegression, ExtremeRegression, MissingSample,
MissingBasis, BasisOnly, SignificantImprovement, BelowMinFailure) and
fallback scenarios. Use with
'sippy serve --data-provider postgres --views config/seed-views.yaml'.
Run from the repository root: the seed reads config/seed-views.yaml.

Drop and recreate the database to re-seed (e.g. docker compose down -v).

GA snapshot seeding assumes a fresh database: the release definitions and the
synthetic Prow runs must come from the same seed run. A reused or hand-edited
database can leave a release inside the GA loader's three-day wait period, or
without eligible runs in the 1-day GA window, which cannot take the
raw-aggregation path; seed then fails its GA snapshot verification. Recreate
the database instead of reusing one with modified release definitions.

Pass the same --component-readiness-time-rounding-factor and
--component-readiness-time-rounding-offset values that 'sippy serve' uses
(both default to the serving defaults). The seeded sample window ends at the
most recent rounding boundary; with mismatched rounding the report and test
details can disagree about the seeded counts.
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.Contains(f.DBFlags.DSN, "amazonaws.com") {
				return fmt.Errorf("refusing to seed synthetic data into a production database")
			}
			if err := f.TimeRounding.Validate(); err != nil {
				return errors.WithMessage(err, "error validating options")
			}

			views, err := loadSeedViews(syntheticViewsFile)
			if err != nil {
				return err
			}
			clock, err := newSeedClock(time.Now(), f.TimeRounding, views)
			if err != nil {
				return err
			}

			dbc, err := f.DBFlags.GetDBClient()
			if err != nil {
				return errors.WithMessage(err, "could not connect to database")
			}

			if f.InitDatabase {
				log.Info("Initializing database schema...")
				t := f.DBFlags.GetPinnedTime()
				if err := dbc.UpdateSchema(t); err != nil {
					return errors.WithMessage(err, "could not migrate database")
				}
				log.Info("Database schema initialized successfully")

				// Create partitions for synthetic releases
				log.Info("Creating partitions for synthetic test data...")
				startDate := clock.now.AddDate(0, 0, -190) // Cover all seed data date ranges
				endDate := clock.now.AddDate(0, 0, 2)      // Small buffer into future
				count, err := dbc.EnsurePartitions(syntheticReleases, startDate, endDate, false)
				if err != nil {
					return errors.WithMessage(err, "could not create partitions")
				}
				log.Infof("Created %d partitions for synthetic releases", count)
			}

			log.Info("Starting to seed test data...")
			return seedSyntheticData(dbc, clock, views)
		},
	}

	f.BindFlags(cmd.Flags())

	return cmd
}

// --- Synthetic data seeding ---

// syntheticJobDef defines a job with its full 9-key variant map.
type syntheticJobDef struct {
	nameTemplate string
	variants     map[string]string
}

// syntheticTestSpec defines a test with deterministic pass/fail counts per release per job.
type syntheticTestSpec struct {
	testID       string
	testName     string
	component    string
	capabilities []string
	// Each entry maps a job name template -> per-release counts.
	// The job template determines which variants the test runs with.
	jobCounts map[string]map[string]testCount // jobTemplate -> release -> counts
}

type testCount struct {
	total   int
	success int
	flake   int
}

var syntheticReleases = []string{"4.22", "4.21", "4.20", "4.19", models.ReleasePresubmits}

var syntheticJobs = []syntheticJobDef{
	{
		nameTemplate: "periodic-ci-openshift-release-master-ci-%s-upgrade-from-stable-4.21-e2e-aws-ovn-upgrade",
		variants: map[string]string{
			"Platform": "aws", "Architecture": "amd64", "Network": "ovn",
			"Topology": "ha", "Installer": "ipi", "FeatureSet": "default",
			"Suite": "unknown", "Upgrade": "minor", "LayeredProduct": "none",
		},
	},
	{
		nameTemplate: "periodic-ci-openshift-release-master-ci-%s-e2e-aws-ovn-amd64",
		variants: map[string]string{
			"Platform": "aws", "Architecture": "amd64", "Network": "ovn",
			"Topology": "ha", "Installer": "ipi", "FeatureSet": "default",
			"Suite": "parallel", "Upgrade": "none", "LayeredProduct": "none",
		},
	},
	{
		nameTemplate: "periodic-ci-openshift-release-master-ci-%s-e2e-aws-ovn-arm64",
		variants: map[string]string{
			"Platform": "aws", "Architecture": "arm64", "Network": "ovn",
			"Topology": "ha", "Installer": "ipi", "FeatureSet": "default",
			"Suite": "parallel", "Upgrade": "none", "LayeredProduct": "none",
		},
	},
	{
		nameTemplate: "periodic-ci-openshift-release-master-ci-%s-e2e-aws-ovn-techpreview-serial",
		variants: map[string]string{
			"Platform": "aws", "Architecture": "amd64", "Network": "ovn",
			"Topology": "ha", "Installer": "ipi", "FeatureSet": "techpreview",
			"Suite": "serial", "Upgrade": "none", "LayeredProduct": "none",
		},
	},
	{
		nameTemplate: "periodic-ci-openshift-release-master-ci-%s-e2e-gcp-ovn-amd64",
		variants: map[string]string{
			"Platform": "gcp", "Architecture": "amd64", "Network": "ovn",
			"Topology": "ha", "Installer": "ipi", "FeatureSet": "default",
			"Suite": "parallel", "Upgrade": "none", "LayeredProduct": "none",
		},
	},
	{
		nameTemplate: "periodic-ci-openshift-release-master-ci-%s-e2e-gcp-ovn-upgrade-micro",
		variants: map[string]string{
			"Platform": "gcp", "Architecture": "amd64", "Network": "ovn",
			"Topology": "ha", "Installer": "ipi", "FeatureSet": "default",
			"Suite": "unknown", "Upgrade": "micro", "LayeredProduct": "none",
		},
	},
	{
		nameTemplate: "periodic-ci-openshift-release-master-ci-%s-e2e-aws-ovn-amd64-capability-networksegmentation",
		variants: map[string]string{
			"Platform": "aws", "Architecture": "amd64", "Network": "ovn",
			"Topology": "ha", "Installer": "ipi", "FeatureSet": "default",
			"Suite": "parallel", "Upgrade": "none", "LayeredProduct": "none",
			"Capability": "NetworkSegmentation",
		},
	},
	{
		nameTemplate: "periodic-ci-openshift-release-master-ci-%s-e2e-aws-ovn-amd64-capability-awsdualstackinstall",
		variants: map[string]string{
			"Platform": "aws", "Architecture": "amd64", "Network": "ovn",
			"Topology": "ha", "Installer": "ipi", "FeatureSet": "default",
			"Suite": "parallel", "Upgrade": "none", "LayeredProduct": "none",
			"Capability": "AWSDualStackInstall",
		},
	},
	// Azure job: Platform:azure is NOT in the default seed view, so results
	// from this job should be filtered out when the default view is active.
	{
		nameTemplate: "periodic-ci-openshift-release-master-ci-%s-e2e-azure-ovn-amd64",
		variants: map[string]string{
			"Platform": "azure", "Architecture": "amd64", "Network": "ovn",
			"Topology": "ha", "Installer": "ipi", "FeatureSet": "default",
			"Suite": "parallel", "Upgrade": "none", "LayeredProduct": "none",
		},
	},
}

// Job template constants for referencing specific jobs in test specs.
const awsAmd64Parallel = "periodic-ci-openshift-release-master-ci-%s-e2e-aws-ovn-amd64"
const awsArm64Parallel = "periodic-ci-openshift-release-master-ci-%s-e2e-aws-ovn-arm64"
const gcpAmd64Parallel = "periodic-ci-openshift-release-master-ci-%s-e2e-gcp-ovn-amd64"
const awsAmd64CapabilityAWSDualStackInstall = "periodic-ci-openshift-release-master-ci-%s-e2e-aws-ovn-amd64-capability-awsdualstackinstall"
const awsAmd64CapabilityNetworkSegmentation = "periodic-ci-openshift-release-master-ci-%s-e2e-aws-ovn-amd64-capability-networksegmentation"
const azureAmd64Parallel = "periodic-ci-openshift-release-master-ci-%s-e2e-azure-ovn-amd64"

// allJobTemplates returns name templates from syntheticJobs for use in test specs
// that should run on every job (e.g. install tests).
func allJobTemplates() []string {
	templates := make([]string, len(syntheticJobs))
	for i, j := range syntheticJobs {
		templates[i] = j.nameTemplate
	}
	return templates
}

// allJobCounts builds a jobCounts map that assigns the given per-release counts
// to every synthetic job. Used for tests like install indicators that run everywhere.
func allJobCounts(releaseCounts map[string]testCount) map[string]map[string]testCount {
	result := make(map[string]map[string]testCount, len(syntheticJobs))
	for _, tpl := range allJobTemplates() {
		result[tpl] = releaseCounts
	}
	return result
}

var syntheticTests = []syntheticTestSpec{
	// --- NotSignificant: appears in 3 jobs across 2 platforms ---
	{
		testID: "test-not-significant", testName: "[sig-arch] Check build pods use all cpu cores",
		component: "comp-NotSignificant", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.21": {100, 95, 0}, "4.22": {100, 93, 0}},
			awsArm64Parallel: {"4.21": {80, 76, 0}, "4.22": {80, 75, 0}},
			gcpAmd64Parallel: {"4.21": {100, 97, 0}, "4.22": {100, 95, 0}},
		},
	},

	// --- SignificantRegression: regressed on aws/amd64, fine elsewhere ---
	{
		testID: "test-significant-regression", testName: "[sig-network] Services should serve endpoints on same port and different protocol",
		component: "comp-SignificantRegression", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.21": {200, 190, 0}, "4.22": {200, 170, 0}},
			awsArm64Parallel: {"4.21": {180, 171, 0}, "4.22": {180, 168, 0}},
			gcpAmd64Parallel: {"4.21": {200, 190, 0}, "4.22": {200, 188, 0}},
		},
	},

	// --- ExtremeRegression: extreme on aws/amd64, significant on others ---
	// Also runs on azure (not in default view) to test variant filtering.
	{
		testID: "test-extreme-regression", testName: "[sig-etcd] etcd leader changes are not excessive",
		component: "comp-ExtremeRegression", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel:   {"4.21": {200, 190, 0}, "4.22": {200, 140, 0}},
			awsArm64Parallel:   {"4.21": {200, 190, 0}, "4.22": {200, 170, 0}},
			gcpAmd64Parallel:   {"4.21": {200, 190, 0}, "4.22": {200, 170, 0}},
			azureAmd64Parallel: {"4.21": {200, 190, 0}, "4.22": {200, 140, 0}},
		},
	},

	// --- MissingSample: test in base, 0 sample runs ---
	{
		testID: "test-missing-sample", testName: "[sig-storage] CSI volumes should be mountable",
		component: "comp-MissingSample", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.21": {100, 95, 0}, "4.22": {0, 0, 0}},
		},
	},

	// --- MissingBasis: test only in sample ---
	{
		testID: "test-missing-basis", testName: "[sig-node] New pod lifecycle test",
		component: "comp-MissingBasis", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.22": {100, 95, 0}},
		},
	},

	// --- NewTestPassRateRegression: new test only in sample, below PassRateRequiredNewTests threshold ---
	{
		testID: "test-new-test-pass-rate-fail", testName: "[sig-node] New flaky pod readiness test",
		component: "comp-NewTestPassRate", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.22": {100, 70, 0}},
		},
	},

	// --- BasisOnly: test in base, absent from sample ---
	{
		testID: "test-basis-only", testName: "[sig-apps] Removed deployment test",
		component: "comp-BasisOnly", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.21": {100, 95, 0}},
		},
	},

	// --- SignificantImprovement: 80% -> 95% ---
	{
		testID: "test-significant-improvement", testName: "[sig-cli] oc adm should handle upgrades gracefully",
		component: "comp-SignificantImprovement", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.21": {200, 160, 0}, "4.22": {200, 190, 0}},
		},
	},

	// --- BelowMinFailure: only 2 failures, below MinimumFailure=3 ---
	{
		testID: "test-below-min-failure", testName: "[sig-auth] RBAC should allow access with valid token",
		component: "comp-BelowMinFailure", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.21": {100, 100, 0}, "4.22": {100, 98, 0}},
		},
	},

	// --- Fallback: 4.21 worse, 4.20 better -> swaps to 4.20 ---
	{
		testID: "test-fallback-improves", testName: "[sig-instrumentation] Metrics should report accurate cpu usage",
		component: "comp-FallbackImproves", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {
				"4.21": {200, 180, 0},
				"4.20": {200, 194, 0},
				"4.22": {200, 160, 0},
			},
		},
	},

	// --- Double fallback: 4.21->4.20->4.19 ---
	{
		testID: "test-fallback-double", testName: "[sig-scheduling] Scheduler should spread pods evenly",
		component: "comp-FallbackDouble", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {
				"4.21": {200, 180, 0},
				"4.20": {200, 186, 0},
				"4.19": {200, 194, 0},
				"4.22": {200, 160, 0},
			},
		},
	},

	// --- Fallback insufficient runs: 4.20 has <60% of 4.21 count ---
	{
		testID: "test-fallback-insufficient-runs", testName: "[sig-network] DNS should resolve cluster services",
		component: "comp-FallbackInsufficient", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {
				"4.21": {1000, 940, 0},
				"4.20": {100, 99, 0},
				"4.22": {1000, 850, 0},
			},
		},
	},

	// --- Feature gate annotated tests ---
	{
		testID: "test-fg-network-segmentation", testName: "[sig-network] [FeatureGate:NetworkSegmentation] pods should communicate across segments",
		component: "Networking / ovn-kubernetes", capabilities: []string{"networking"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.21": {100, 95, 0}, "4.22": {100, 93, 0}},
			gcpAmd64Parallel: {"4.21": {100, 97, 0}, "4.22": {100, 95, 0}},
		},
	},
	{
		testID: "test-fg-network-segmentation-2", testName: "[sig-network] [FeatureGate:NetworkSegmentation] network policy should enforce segmentation",
		component: "Networking / ovn-kubernetes", capabilities: []string{"networking"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.21": {100, 94, 0}, "4.22": {100, 92, 0}},
		},
	},
	{
		testID: "test-fg-aws-dual-stack-install", testName: "[sig-installer] [FeatureGate:AWSDualStackInstall] specific test for the dual stack install feature",
		component: "Installer / openshift-installer", capabilities: []string{"AWSDualStackInstall"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.22": {50, 48, 0}},
		},
	},
	{
		testID: "test-cap-aws-dual-stack-install", testName: "install should succeed: infrastructure",
		component: "Installer / openshift-installer", capabilities: []string{"install"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64CapabilityAWSDualStackInstall: {"4.22": {50, 47, 0}},
		},
	},

	// --- Tests on azure (Platform:azure not in the default view, used to test variant filtering) ---
	{
		testID: "test-azure-networking", testName: "[sig-network] Azure load balancer should distribute traffic",
		component: "comp-AzureNetworking", capabilities: []string{"networking"},
		jobCounts: map[string]map[string]testCount{
			azureAmd64Parallel: {"4.21": {100, 95, 0}, "4.22": {100, 80, 0}},
		},
	},

	// --- Capability regression tests: tests on capability jobs with low pass rates ---
	{
		testID: "test-cap-regression-netseg", testName: "[sig-network] network connectivity should be reliable across nodes",
		component: "Networking / ovn-kubernetes", capabilities: []string{"networking"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64CapabilityNetworkSegmentation: {"4.22": {100, 85, 0}},
		},
	},
	{
		testID: "test-cap-regression-unpromoted-gate", testName: "[sig-network] [OCPFeatureGate:UnpromotedTestGate] should handle traffic correctly",
		component: "Networking / ovn-kubernetes", capabilities: []string{"networking"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64CapabilityNetworkSegmentation: {"4.22": {100, 80, 0}},
		},
	},
	{
		testID: "test-cap-regression-awsdualstack", testName: "[sig-network] dual stack services should route correctly",
		component: "Networking / ovn-kubernetes", capabilities: []string{"networking"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64CapabilityAWSDualStackInstall: {"4.22": {100, 88, 0}},
		},
	},

	// --- Cross-compare regressions: arm64 significantly worse than amd64 ---
	{
		testID: "test-arm64-memory", testName: "[sig-node] Memory management should handle large allocations",
		component: "comp-NodeStability", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.21": {200, 190, 0}, "4.22": {200, 190, 0}},
			awsArm64Parallel: {"4.21": {180, 171, 0}, "4.22": {180, 140, 0}},
		},
	},
	// Similar name for potential match (will not be triaged, providing a match candidate)
	{
		testID: "test-arm64-memory-dealloc", testName: "[sig-node] Memory management should handle large deallocations",
		component: "comp-NodeStability", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.21": {200, 190, 0}, "4.22": {200, 188, 0}},
			awsArm64Parallel: {"4.21": {180, 171, 0}, "4.22": {180, 135, 0}},
		},
	},
	// Another cross-compare regression: arm64 drops significantly
	{
		testID: "test-arm64-container-startup", testName: "[sig-node] Container lifecycle should start containers promptly",
		component: "comp-NodeStability", capabilities: []string{"cap1"},
		jobCounts: map[string]map[string]testCount{
			awsAmd64Parallel: {"4.21": {200, 190, 0}, "4.22": {200, 192, 0}},
			awsArm64Parallel: {"4.21": {180, 171, 0}, "4.22": {180, 142, 0}},
		},
	},

	// --- Install / health indicator tests: run on every job, every release ---
	{
		testID: "test-install-overall", testName: "install should succeed: overall",
		component: "comp-Install", capabilities: []string{"install"},
		jobCounts: allJobCounts(map[string]testCount{
			"4.22": {100, 95, 0}, "4.21": {100, 96, 0}, "4.20": {100, 97, 0}, "4.19": {100, 97, 0},
		}),
	},
	{
		testID: "test-install-config", testName: "install should succeed: configuration",
		component: "comp-Install", capabilities: []string{"install"},
		jobCounts: allJobCounts(map[string]testCount{
			"4.22": {100, 97, 0}, "4.21": {100, 98, 0}, "4.20": {100, 98, 0}, "4.19": {100, 98, 0},
		}),
	},
	{
		testID: "test-install-bootstrap", testName: "install should succeed: cluster bootstrap",
		component: "comp-Install", capabilities: []string{"install"},
		jobCounts: allJobCounts(map[string]testCount{
			"4.22": {100, 96, 0}, "4.21": {100, 97, 0}, "4.20": {100, 97, 0}, "4.19": {100, 97, 0},
		}),
	},
	{
		testID: "test-install-other", testName: "install should succeed: other",
		component: "comp-Install", capabilities: []string{"install"},
		jobCounts: allJobCounts(map[string]testCount{
			"4.22": {100, 98, 0}, "4.21": {100, 99, 0}, "4.20": {100, 99, 0}, "4.19": {100, 99, 0},
		}),
	},
	{
		testID: "test-install-infra", testName: "install should succeed: infrastructure",
		component: "comp-Install", capabilities: []string{"install"},
		jobCounts: allJobCounts(map[string]testCount{
			"4.22": {100, 96, 0}, "4.21": {100, 97, 0}, "4.20": {100, 97, 0}, "4.19": {100, 97, 0},
		}),
	},
	{
		testID: "test-upgrade", testName: "[sig-sippy] upgrade should work",
		component: "comp-Install", capabilities: []string{"upgrade"},
		jobCounts: allJobCounts(map[string]testCount{
			"4.22": {100, 94, 0}, "4.21": {100, 95, 0}, "4.20": {100, 96, 0}, "4.19": {100, 96, 0},
		}),
	},
	{
		testID: "test-openshift-tests", testName: "[sig-sippy] openshift-tests should work",
		component: "comp-Install", capabilities: []string{"tests"},
		jobCounts: allJobCounts(map[string]testCount{
			"4.22": {100, 90, 0}, "4.21": {100, 92, 0}, "4.20": {100, 93, 0}, "4.19": {100, 93, 0},
		}),
	},
}

// seedSampleView names the seed view whose sample window the current release's job runs fill.
const seedSampleView string = "4.22-main"

// seedClock pins the reference time and the server's sample-window rounding for one
// seed run. Resolving every job and release against the same clock keeps the fixture
// deterministic even if a bulk seed crosses a UTC midnight or rounding boundary.
type seedClock struct {
	now            time.Time // always UTC
	roundingFactor time.Duration
	roundingOffset time.Duration
	// sample is seedSampleView's sample release resolved at now, exactly as the server resolves it.
	sample reqopts.Release
}

// newSeedClock pins now (normalized to UTC) and resolves seedSampleView's sample window against it
// through the same parser the server uses, so the seed follows the view if its window changes.
func newSeedClock(now time.Time, rounding flags.CRTimeRoundingFlags, views apitype.SippyViews) (seedClock, error) {
	c := seedClock{now: now.UTC(), roundingFactor: rounding.Factor, roundingOffset: rounding.Offset}
	sampleRelease, err := seedViewSampleRelease(views, seedSampleView)
	if err != nil {
		return seedClock{}, err
	}
	// The sample window is relative to now, so no release metadata (GA dates) is needed.
	c.sample, err = c.resolveViewRelease(nil, "sample", sampleRelease)
	if err != nil {
		return seedClock{}, fmt.Errorf("resolving sample window of seed view %s: %w", seedSampleView, err)
	}
	return c, nil
}

// resolveViewRelease resolves a view's relative release window at the pinned time with the
// server's rounding.
func (c seedClock) resolveViewRelease(releases []sippyv1.Release, releaseType string, viewRelease reqopts.RelativeRelease) (reqopts.Release, error) {
	return utils.GetViewReleaseOptionsAt(c.now, releases, releaseType, viewRelease, c.roundingFactor, c.roundingOffset)
}

// window returns the start/end times for a release's test data.
//
// The sample release's runs fill the seed view's sample window as the server resolves it, which
// ends at the most recent rounding boundary. The report aggregates whole days while test details
// filter exact run timestamps, so any run after the boundary would only be counted by the report.
func (c seedClock) window(release string) (start, end time.Time) {
	if release == c.sample.Name {
		return c.sample.Start, c.sample.End
	}
	return historicalReleaseWindow(release, c.now)
}

// historicalReleaseWindow returns the start/end times for the test data of a release other than
// the seed view's sample release, relative to now truncated to the hour.
func historicalReleaseWindow(release string, now time.Time) (start, end time.Time) {
	hour := now.Truncate(time.Hour)
	switch release {
	case "4.21":
		return hour.Add(-60 * 24 * time.Hour), hour.Add(-30 * 24 * time.Hour)
	case "4.20":
		return hour.Add(-120 * 24 * time.Hour), hour.Add(-90 * 24 * time.Hour)
	case "4.19":
		return hour.Add(-180 * 24 * time.Hour), hour.Add(-150 * 24 * time.Hour)
	default:
		return hour.Add(-14 * 24 * time.Hour), hour
	}
}

// loadSeedViews reads the Component Readiness views that the seed tracks regressions for and that
// 'sippy serve --views' must be given to show the seeded data. It goes through the same parsing and
// validation as 'sippy serve --views', so the seed never accepts views the server would reject.
func loadSeedViews(path string) (apitype.SippyViews, error) {
	views, err := (&flags.ComponentReadinessFlags{ComponentReadinessViewsFile: path}).ParseViewsFile()
	if err != nil {
		return apitype.SippyViews{}, fmt.Errorf("loading seed views: %w", err)
	}
	return *views, nil
}

// seedViewSampleRelease returns the relative sample release of the named seed view.
func seedViewSampleRelease(views apitype.SippyViews, name string) (reqopts.RelativeRelease, error) {
	for _, view := range views.ComponentReadiness {
		if view.Name == name {
			return view.SampleRelease, nil
		}
	}
	return reqopts.RelativeRelease{}, fmt.Errorf("seed view %s not found", name)
}

// seededRegressionOpened returns the historical opened time for a seeded regression in release:
// the start of the release's seeded failure window. syncRegressions opens regressions at this time
// because the wall clock would leave no selectable resolution date between "opened" and today when
// exercising force close against a freshly seeded database.
func seededRegressionOpened(clock seedClock, release string) time.Time {
	start, _ := clock.window(release)
	return start
}

func seedSyntheticData(dbc *db.DB, clock seedClock, views apitype.SippyViews) error {
	// Check if data already exists
	var count int64
	if err := dbc.DB.Model(&models.ProwJob{}).Count(&count).Error; err != nil {
		return fmt.Errorf("failed to check for existing data: %w", err)
	}
	if count > 0 {
		log.WithField("prowJobs", count).
			Info("Database already contains seed data, skipping bulk seed and refreshing rerunnable seed records. Drop and recreate the database to fully re-seed (e.g. docker compose down -v).")
		if err := createLabelsAndSymptoms(dbc); err != nil {
			return errors.WithMessage(err, "failed to create labels and symptoms")
		}
		// Feature gates use FirstOrCreate and are safe to re-run on an existing DB.
		if err := seedFeatureGates(dbc); err != nil {
			return errors.WithMessage(err, "failed to seed feature gates")
		}
		return nil
	}

	if err := seedReleaseDefinitions(dbc, clock); err != nil {
		return errors.WithMessage(err, "failed to seed release definitions")
	}
	log.Info("Seeded release definitions")

	if err := createTestSuite(dbc, "synthetic"); err != nil {
		return errors.WithMessage(err, "failed to create test suite")
	}
	log.Info("Created test suite 'synthetic'")

	if err := seedProwJobs(dbc); err != nil {
		return err
	}

	if err := seedTestsAndOwnerships(dbc); err != nil {
		return err
	}

	totalRuns, totalResults, err := seedJobRunsAndResults(dbc, clock)
	if err != nil {
		return err
	}

	if err := seedPresubmitData(dbc, clock); err != nil {
		return errors.WithMessage(err, "failed to seed presubmit data")
	}
	log.Info("Seeded presubmit/PR test data")

	if err := createLabelsAndSymptoms(dbc); err != nil {
		return errors.WithMessage(err, "failed to create labels and symptoms")
	}

	if err := seedFeatureGates(dbc); err != nil {
		return errors.WithMessage(err, "failed to seed feature gates")
	}

	log.Info("Refreshing materialized views...")
	seedToday := civil.DateOf(clock.now)
	seedStart := seedToday.AddDays(-190)
	seedEnd := seedToday
	for _, table := range []string{"daily-totals", "cumulative-summaries"} {
		if err := sippyserver.BackfillData(dbc, table, seedStart, seedEnd, syntheticReleases); err != nil {
			return fmt.Errorf("failed to backfill %s: %w", table, err)
		}
	}

	if err := seedGARawTestData(dbc); err != nil {
		return errors.WithMessage(err, "failed to seed GA raw test data")
	}
	log.Info("Seeded GA raw test data")

	if err := seedReleasePayloads(dbc, clock); err != nil {
		return errors.WithMessage(err, "failed to seed release payloads")
	}
	log.Info("Seeded release payloads")

	if err := seedTestOutputsForPeriodicJobs(dbc, clock); err != nil {
		return errors.WithMessage(err, "failed to seed periodic test outputs")
	}
	log.Info("Seeded test outputs for periodic jobs")

	if err := sippyserver.RefreshData(context.Background(), dbc, nil, sippyserver.RefreshOptions{}); err != nil {
		return fmt.Errorf("failed to refresh data: %w", err)
	}

	log.Info("Syncing regressions...")
	if err := syncRegressions(dbc, clock, views); err != nil {
		return errors.WithMessage(err, "failed to sync regressions")
	}

	if err := seedRegressionJobRuns(dbc, clock); err != nil {
		return errors.WithMessage(err, "failed to seed regression job runs")
	}
	log.Info("Seeded regression job runs")

	if err := seedBugsAndTriages(dbc, clock); err != nil {
		return errors.WithMessage(err, "failed to seed bugs and triages")
	}
	log.Info("Seeded bugs and triages")

	if err := seedHistoricalRegressions(dbc, clock, views); err != nil {
		return errors.WithMessage(err, "failed to seed historical regressions")
	}

	if err := seedJobRunLabels(dbc, clock); err != nil {
		return errors.WithMessage(err, "failed to seed job run labels")
	}
	log.Info("Seeded job run labels")

	if err := seedDisruptionEpisodes(dbc.DB, civil.DateOf(clock.now)); err != nil {
		return fmt.Errorf("seed disruption episodes: %w", err)
	}

	log.Infof("Seeded synthetic data: %d ProwJobRuns, %d test results across %d releases",
		totalRuns, totalResults, len(syntheticReleases))
	return nil
}

func seedReleaseDefinitions(dbc *db.DB, clock seedClock) error {
	today := civil.DateOf(clock.now)
	allCaps := pq.StringArray{models.CapComponentReadiness, models.CapFeatureGates, models.CapMetrics, models.CapPayloadTags, models.CapSippyClassic}

	type relMeta struct {
		previous string
		gaDays   int // negative = days before now; 0 = no GA (in development)
	}
	meta := map[string]relMeta{
		"4.19": {previous: "4.18", gaDays: -289},
		"4.20": {previous: "4.19", gaDays: -163},
		"4.21": {previous: "4.20", gaDays: -58},
		"4.22": {previous: "4.21"},
	}

	for _, release := range syntheticReleases {
		var def models.ReleaseDefinition

		if release == models.ReleasePresubmits {
			def = models.ReleaseDefinition{
				Release:      release,
				Product:      "OCP",
				Status:       "Development",
				Capabilities: pq.StringArray{models.CapPullRequests, models.CapSippyClassic},
			}
		} else {
			m := meta[release]
			parts := strings.Split(release, ".")
			major, minor := 0, 0
			if len(parts) >= 2 {
				_, _ = fmt.Sscanf(parts[0], "%d", &major)
				_, _ = fmt.Sscanf(parts[1], "%d", &minor)
			}

			develStart := today.AddDays(m.gaDays - 180)
			def = models.ReleaseDefinition{
				Release:              release,
				Major:                major,
				Minor:                minor,
				PreviousRelease:      m.previous,
				DevelopmentStartDate: &develStart,
				Product:              "OCP",
				Status:               "Full Support",
				Capabilities:         allCaps,
			}
			if m.gaDays != 0 {
				ga := today.AddDays(m.gaDays)
				def.GADate = &ga
			}
		}

		if err := dbc.DB.Where("release = ?", release).FirstOrCreate(&def).Error; err != nil {
			return fmt.Errorf("failed to create release definition %s: %w", release, err)
		}
	}
	return nil
}

func seedProwJobs(dbc *db.DB) error {
	for _, release := range syntheticReleases {
		for _, job := range syntheticJobs {
			name := fmt.Sprintf(job.nameTemplate, release)
			variants := variantMapToArray(job.variants)
			prowJob := models.ProwJob{
				Kind:     models.ProwKind("periodic"),
				Name:     name,
				Release:  release,
				Variants: variants,
			}
			var existing models.ProwJob
			if err := dbc.DB.Where("name = ?", name).FirstOrCreate(&existing, prowJob).Error; err != nil {
				return fmt.Errorf("failed to create ProwJob %s: %w", name, err)
			}
		}
	}
	log.Infof("Created ProwJobs for %d releases x %d jobs", len(syntheticReleases), len(syntheticJobs))
	return nil
}

type testInfo struct {
	name         string
	uniqueID     string
	component    string
	capabilities []string
}

func seedTestsAndOwnerships(dbc *db.DB) error {
	var suite models.Suite
	if err := dbc.DB.Where("name = ?", "synthetic").First(&suite).Error; err != nil {
		return fmt.Errorf("failed to find suite: %w", err)
	}

	seenTests := map[string]testInfo{}
	for _, ts := range syntheticTests {
		if _, ok := seenTests[ts.testName]; !ok {
			seenTests[ts.testName] = testInfo{
				name:         ts.testName,
				uniqueID:     ts.testID,
				component:    ts.component,
				capabilities: ts.capabilities,
			}
		}
	}

	for _, info := range seenTests {
		testModel := models.Test{Name: info.name}
		var existingTest models.Test
		if err := dbc.DB.Where("name = ?", info.name).FirstOrCreate(&existingTest, testModel).Error; err != nil {
			return fmt.Errorf("failed to create Test %s: %w", info.name, err)
		}

		ownership := models.TestOwnership{
			UniqueID:     info.uniqueID,
			Name:         info.name,
			TestID:       existingTest.ID,
			Suite:        "synthetic",
			SuiteID:      &suite.ID,
			Component:    info.component,
			Capabilities: info.capabilities,
		}
		var existingOwnership models.TestOwnership
		if err := dbc.DB.Where("name = ? AND suite = ?", info.name, "synthetic").FirstOrCreate(&existingOwnership, ownership).Error; err != nil {
			return fmt.Errorf("failed to create TestOwnership for %s: %w", info.name, err)
		}
	}
	log.Infof("Created %d tests with ownership records", len(seenTests))
	return nil
}

type jobReleaseKey struct {
	jobTemplate string
	release     string
}

func seedJobRunsAndResults(dbc *db.DB, clock seedClock) (int, int, error) {
	var suite models.Suite
	if err := dbc.DB.Where("name = ?", "synthetic").First(&suite).Error; err != nil {
		return 0, 0, fmt.Errorf("failed to find suite: %w", err)
	}

	maxRuns := map[jobReleaseKey]int{}
	for _, ts := range syntheticTests {
		for jobTpl, releaseCounts := range ts.jobCounts {
			for release, counts := range releaseCounts {
				key := jobReleaseKey{jobTpl, release}
				if counts.total > maxRuns[key] {
					maxRuns[key] = counts.total
				}
			}
		}
	}

	testIDsByName := map[string]uint{}
	var allTests []models.Test
	if err := dbc.DB.Find(&allTests).Error; err != nil {
		return 0, 0, fmt.Errorf("failed to fetch tests: %w", err)
	}
	for _, t := range allTests {
		testIDsByName[t.Name] = t.ID
	}

	totalRuns := 0
	totalResults := 0
	for jrKey, runCount := range maxRuns {
		if runCount == 0 {
			continue
		}

		jobName := fmt.Sprintf(jrKey.jobTemplate, jrKey.release)
		var prowJob models.ProwJob
		if err := dbc.DB.Where("name = ?", jobName).First(&prowJob).Error; err != nil {
			return 0, 0, fmt.Errorf("failed to find ProwJob %s: %w", jobName, err)
		}

		start, end := clock.window(jrKey.release)
		runs, results, err := seedRunsForJob(dbc, &suite, prowJob, start, end, runCount, syntheticJobResults(jrKey), testIDsByName)
		if err != nil {
			return 0, 0, err
		}
		totalRuns += runs
		totalResults += results

		log.Debugf("Created %d runs for %s", runCount, jobName)
	}

	runs, results, err := seedHistoricalRegressionRuns(dbc, clock, &suite, testIDsByName)
	if err != nil {
		return 0, 0, err
	}
	return totalRuns + runs, totalResults + results, nil
}

// seededTestResults are the results one test records across a job's seeded runs.
type seededTestResults struct {
	testName string
	counts   testCount
}

// syntheticJobResults returns the results each synthetic test records in the job and release of
// jrKey, in syntheticTests order.
func syntheticJobResults(jrKey jobReleaseKey) []seededTestResults {
	var results []seededTestResults
	for _, ts := range syntheticTests {
		counts, ok := ts.jobCounts[jrKey.jobTemplate][jrKey.release]
		if !ok || counts.total == 0 {
			continue
		}
		results = append(results, seededTestResults{testName: ts.testName, counts: counts})
	}
	return results
}

func createProwJobRun(dbc *db.DB, run *models.ProwJobRun) error {
	return dbc.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(run).Error; err != nil {
			return fmt.Errorf("creating ProwJobRun: %w", err)
		}

		idMap := models.ProwJobRunIDMap{
			ID:             run.ID,
			ProwJobRelease: run.ProwJobRelease,
			Timestamp:      run.Timestamp,
		}
		if err := tx.Create(&idMap).Error; err != nil {
			return fmt.Errorf("creating ProwJobRunIDMap for run %d: %w", run.ID, err)
		}
		return nil
	})
}

// seedRunsForJob creates runCount runs of prowJob spread over [start, end), plus infrastructure
// failures, and records each test's results on the first counts.total of those runs.
func seedRunsForJob(dbc *db.DB, suite *models.Suite, prowJob models.ProwJob, start, end time.Time, runCount int, tests []seededTestResults, testIDsByName map[string]uint) (int, int, error) {
	timestamps := seededRunTimestamps(start, end, runCount+seededInfraRuns)
	totalRuns := len(timestamps)
	runKeys := make([]models.ProwJobRunIDMap, totalRuns)
	for i, timestamp := range timestamps {
		run := models.ProwJobRun{
			ProwJobID:      prowJob.ID,
			ProwJobRelease: prowJob.Release,
			Cluster:        "build01",
			Timestamp:      timestamp,
			Duration:       3 * time.Hour,
		}
		if err := createProwJobRun(dbc, &run); err != nil {
			return 0, 0, fmt.Errorf("failed to create ProwJobRun: %w", err)
		}
		runKeys[i] = models.ProwJobRunIDMap{
			ID:             run.ID,
			ProwJobRelease: run.ProwJobRelease,
			Timestamp:      run.Timestamp,
		}
	}

	runsWithFailure := map[uint]bool{}
	totalResults := 0

	for _, ts := range tests {
		counts := ts.counts
		testID, ok := testIDsByName[ts.testName]
		if !ok {
			return 0, 0, fmt.Errorf("test %q not found in DB", ts.testName)
		}

		for i := 0; i < counts.total && i < runCount; i++ {
			status := seededTestStatus(i, counts)
			if status == int(v1.TestStatusFailure) {
				runsWithFailure[runKeys[i].ID] = true
			}

			result := models.ProwJobRunTest{
				ProwJobRunID:        runKeys[i].ID,
				ProwJobID:           prowJob.ID,
				ProwJobRunRelease:   runKeys[i].ProwJobRelease,
				ProwJobRunTimestamp: runKeys[i].Timestamp,
				TestID:              testID,
				SuiteID:             &suite.ID,
				Status:              status,
				Duration:            5.0,
				CreatedAt:           runKeys[i].Timestamp,
			}
			if err := dbc.DB.Create(&result).Error; err != nil {
				return 0, 0, fmt.Errorf("failed to create ProwJobRunTest: %w", err)
			}
			totalResults++
		}
	}

	// Set OverallResult on all runs
	for i, runKey := range runKeys {
		var overallResult v1.JobOverallResult
		var succeeded, failed bool

		if i >= runCount {
			overallResult = v1.JobInternalInfrastructureFailure
			failed = true
		} else if runsWithFailure[runKey.ID] {
			overallResult = v1.JobTestFailure
			failed = true
		} else {
			overallResult = v1.JobSucceeded
			succeeded = true
		}

		updates := map[string]any{
			"overall_result":         overallResult,
			"succeeded":              succeeded,
			"failed":                 failed,
			"infrastructure_failure": i >= runCount,
		}
		if i >= runCount {
			updates["labels"] = pq.StringArray{"InfraFailure"}
		}

		if err := dbc.DB.Model(&models.ProwJobRun{}).
			Where("id = ? AND prow_job_release = ? AND timestamp = ?", runKey.ID, runKey.ProwJobRelease, runKey.Timestamp).
			Updates(updates).Error; err != nil {
			return 0, 0, fmt.Errorf("failed to update ProwJobRun result: %w", err)
		}
	}

	// Update test_failures and test_flakes counts
	if err := dbc.DB.Exec(`
		UPDATE prow_job_runs SET
			test_failures = COALESCE((
				SELECT COUNT(*) FROM prow_job_run_tests
				WHERE prow_job_run_id = prow_job_runs.id
				AND prow_job_run_release = prow_job_runs.prow_job_release
				AND prow_job_run_timestamp = prow_job_runs.timestamp
				AND status = ?
			), 0),
			test_flakes = COALESCE((
				SELECT COUNT(*) FROM prow_job_run_tests
				WHERE prow_job_run_id = prow_job_runs.id
				AND prow_job_run_release = prow_job_runs.prow_job_release
				AND prow_job_run_timestamp = prow_job_runs.timestamp
				AND status = ?
			), 0)
		WHERE prow_job_id = ? AND prow_job_release = ?
			AND timestamp >= ? AND timestamp < ?`,
		int(v1.TestStatusFailure), int(v1.TestStatusFlake), prowJob.ID, prowJob.Release, start, end).Error; err != nil {
		return 0, 0, fmt.Errorf("updating test counts for prow job %s: %w", prowJob.Name, err)
	}

	return totalRuns, totalResults, nil
}

// seededRunTimestamps spaces count job runs evenly across [start, end).
func seededRunTimestamps(start, end time.Time, count int) []time.Time {
	if count <= 0 {
		return nil
	}
	interval := end.Sub(start) / time.Duration(count)
	timestamps := make([]time.Time, count)
	for i := range timestamps {
		timestamps[i] = start.Add(time.Duration(i) * interval)
	}
	return timestamps
}

// seededTestStatus returns the status of the i-th of counts.total results for a test.
//
// Failures and flakes are spread evenly across the runs rather than grouped at the end,
// so the intended pass rate holds for any contiguous slice of the window. Grouping them
// at the end concentrated every failure in the final hours, where small differences in
// window boundaries between APIs changed the outcome.
func seededTestStatus(i int, counts testCount) int {
	if counts.total <= 0 {
		return int(v1.TestStatusSuccess)
	}
	failures := counts.total - counts.success
	if spreadHit(i, failures, counts.total) {
		return int(v1.TestStatusFailure)
	}
	// Index among the non-failing results, to spread flakes across the successes.
	successIdx := i - (i+1)*failures/counts.total
	if spreadHit(successIdx, counts.flake, counts.success) {
		return int(v1.TestStatusFlake)
	}
	return int(v1.TestStatusSuccess)
}

// spreadHit reports whether position i is one of hits positions spread evenly over n.
func spreadHit(i, hits, n int) bool {
	if hits <= 0 || n <= 0 {
		return false
	}
	return (i+1)*hits/n > i*hits/n
}

// syncRegressions runs regression tracking over every seed view with tracking enabled, resolved at
// the pinned clock. Regressions it opens are stamped with seededRegressionOpened for the view's
// sample release; regressions that already exist keep their opened time.
func syncRegressions(dbc *db.DB, clock seedClock, views apitype.SippyViews) error {
	provider := pgprovider.NewPostgresProvider(dbc, nil)
	ctx := context.Background()

	releases, err := provider.QueryReleases(ctx)
	if err != nil {
		return fmt.Errorf("querying releases: %w", err)
	}

	backend := componentreadiness.NewPostgresRegressionStore(dbc, nil)
	rLog := log.WithField("source", "seed-regression-sync")

	// Aggregate active IDs per release across all enabled views before closing.
	releaseActiveIDs := map[string]sets.Set[uint]{}

	for _, view := range views.ComponentReadiness {
		if !view.RegressionTracking.Enabled {
			rLog.WithField("view", view.Name).Info("skipping view with regression tracking disabled")
			continue
		}
		opened := seededRegressionOpened(clock, view.SampleRelease.Name)
		viewBackend := componentreadiness.NewPostgresRegressionStore(dbc, nil,
			componentreadiness.WithOpenedAt(func() time.Time { return opened }))

		reportOpts, err := utils.ViewRequestOptionsAt(clock.now, view, releases, cache.RequestOptions{
			CRTimeRoundingFactor: clock.roundingFactor,
			CRTimeRoundingOffset: clock.roundingOffset,
		})
		if err != nil {
			return fmt.Errorf("error resolving request options for view %s: %w", view.Name, err)
		}
		if !view.PrimeCache.Enabled {
			reportOpts.CacheOption.SkipCacheWrites = true
		}

		report, reportErrs := componentreadiness.GetComponentReport(ctx, provider, dbc, reportOpts, "")
		if len(reportErrs) > 0 {
			for _, e := range reportErrs {
				rLog.WithError(e).Warn("report generation error")
			}
			return fmt.Errorf("error generating component report for view %s", view.Name)
		}

		activeRegs, err := componentreadiness.SyncRegressionsForReport(viewBackend, view, rLog, &report)
		if err != nil {
			return fmt.Errorf("error syncing regressions for view %s: %w", view.Name, err)
		}
		for _, reg := range activeRegs {
			if err := viewBackend.UpsertRegressionView(reg.ID, view.Name); err != nil {
				return fmt.Errorf("error upserting view %s for regression %d: %w", view.Name, reg.ID, err)
			}
		}

		release := view.SampleRelease.Name
		if _, ok := releaseActiveIDs[release]; !ok {
			releaseActiveIDs[release] = sets.New[uint]()
		}
		for _, r := range activeRegs {
			releaseActiveIDs[release].Insert(r.ID)
		}

		rLog.Infof("synced regressions for view %s: %d active", view.Name, len(activeRegs))
	}

	// Close regressions no longer active in any enabled view for each release.
	closeTime := clock.now
	for release, activeIDs := range releaseActiveIDs {
		allRegs, err := backend.ListCurrentRegressionsForRelease(release)
		if err != nil {
			return fmt.Errorf("error listing regressions for release %s: %w", release, err)
		}
		for _, reg := range allRegs {
			if !activeIDs.Has(reg.ID) && !reg.Closed.Valid {
				reg.Closed = sql.NullTime{Valid: true, Time: closeTime}
				if err := backend.UpdateRegression(reg); err != nil {
					return fmt.Errorf("error closing regression %d: %w", reg.ID, err)
				}
			}
		}
	}

	if err := backend.ResolveTriages(); err != nil {
		return fmt.Errorf("error resolving triages: %w", err)
	}

	return nil
}

func seedPresubmitData(dbc *db.DB, clock seedClock) error {
	now := clock.now.Truncate(time.Hour)

	var suite models.Suite
	if err := dbc.DB.Where("name = ?", "synthetic").First(&suite).Error; err != nil {
		return fmt.Errorf("failed to find suite: %w", err)
	}

	// Look up existing test records to reuse
	testNames := []string{
		"install should succeed: overall",
		"[sig-network] Services should serve endpoints on same port and different protocol",
	}
	testsByName := map[string]uint{}
	for _, name := range testNames {
		var t models.Test
		if err := dbc.DB.Where("name = ?", name).First(&t).Error; err != nil {
			return fmt.Errorf("failed to find test %q: %w", name, err)
		}
		testsByName[name] = t.ID
	}

	// Create presubmit ProwJobs
	presubmitJobs := []models.ProwJob{
		{
			Kind:    models.ProwKind("presubmit"),
			Name:    "openshift-origin-ci-5.0-e2e-aws-ovn-upgrade",
			Release: models.ReleasePresubmits,
			Variants: pq.StringArray{
				"Architecture:amd64", "FeatureSet:default", "Installer:ipi",
				"LayeredProduct:none", "Network:ovn", "Platform:aws",
				"Suite:unknown", "Topology:ha", "Upgrade:minor",
			},
		},
		{
			Kind:    models.ProwKind("presubmit"),
			Name:    "openshift-origin-ci-5.0-e2e-gcp-ovn-amd64",
			Release: models.ReleasePresubmits,
			Variants: pq.StringArray{
				"Architecture:amd64", "FeatureSet:default", "Installer:ipi",
				"LayeredProduct:none", "Network:ovn", "Platform:gcp",
				"Suite:parallel", "Topology:ha", "Upgrade:none",
			},
		},
	}

	for i, pj := range presubmitJobs {
		if err := dbc.DB.Create(&pj).Error; err != nil {
			return fmt.Errorf("failed to create presubmit ProwJob %s: %w", pj.Name, err)
		}
		presubmitJobs[i] = pj
	}

	// Create ProwPullRequests
	// PR 99001 has two SHAs to exercise the latest_sha_only filter: an older
	// SHA linked to the earliest run, and a newer SHA linked to the rest.
	prs := []models.ProwPullRequest{
		{
			Org:    "openshift",
			Repo:   "origin",
			Number: 99001,
			Author: "test-author-1",
			Title:  "Test PR 99001",
			SHA:    "abc123def456",
			Link:   "https://github.com/openshift/origin/pull/99001",
		},
		{
			Org:    "openshift",
			Repo:   "origin",
			Number: 99002,
			Author: "test-author-2",
			Title:  "Test PR 99002",
			SHA:    "789abc012def",
			Link:   "https://github.com/openshift/origin/pull/99002",
		},
	}
	oldSHAPR := models.ProwPullRequest{
		Org:    "openshift",
		Repo:   "origin",
		Number: 99001,
		Author: "test-author-1",
		Title:  "Test PR 99001",
		SHA:    "old111old222",
		Link:   "https://github.com/openshift/origin/pull/99001?old=1",
	}

	for i, pr := range prs {
		if err := dbc.DB.Create(&pr).Error; err != nil {
			return fmt.Errorf("failed to create ProwPullRequest %d: %w", pr.Number, err)
		}
		prs[i] = pr
	}
	if err := dbc.DB.Create(&oldSHAPR).Error; err != nil {
		return fmt.Errorf("failed to create old-SHA ProwPullRequest: %w", err)
	}

	// Create runs: 3 runs per job, PR 99001 gets job[0] runs, PR 99002 gets job[1] runs
	type runInfo struct {
		run   models.ProwJobRun
		prIdx int
	}
	var runs []runInfo

	for jobIdx, pj := range presubmitJobs {
		for i := 0; i < 3; i++ {
			timestamp := now.Add(-time.Duration(3-i) * 20 * time.Hour)
			run := models.ProwJobRun{
				ProwJobID:      pj.ID,
				ProwJobRelease: models.ReleasePresubmits,
				Cluster:        "build01",
				Timestamp:      timestamp,
				Duration:       2 * time.Hour,
				OverallResult:  v1.JobTestFailure,
				Failed:         true,
			}
			if err := createProwJobRun(dbc, &run); err != nil {
				return fmt.Errorf("failed to create ProwJobRun: %w", err)
			}
			runs = append(runs, runInfo{run: run, prIdx: jobIdx})
		}
	}

	// Link runs to PRs via join table.
	// The first run of job[0] (oldest for PR 99001) links to oldSHAPR so that
	// the latest_sha_only filter has something to exclude.
	for runIdx, ri := range runs {
		prID := prs[ri.prIdx].ID
		if ri.prIdx == 0 && runIdx == 0 {
			prID = oldSHAPR.ID
		}
		jrpr := models.ProwJobRunProwPullRequest{
			ProwJobRunID:        ri.run.ID,
			ProwPullRequestID:   prID,
			ProwJobRunRelease:   models.ReleasePresubmits,
			ProwJobRunTimestamp: ri.run.Timestamp,
		}
		if err := dbc.DB.Create(&jrpr).Error; err != nil {
			return fmt.Errorf("failed to create ProwJobRunProwPullRequest: %w", err)
		}
	}

	// Create test results with mixed statuses
	installTestID := testsByName["install should succeed: overall"]
	networkTestID := testsByName["[sig-network] Services should serve endpoints on same port and different protocol"]

	for _, ri := range runs {
		// Failure result for install test
		failResult := models.ProwJobRunTest{
			ProwJobRunID:        ri.run.ID,
			ProwJobID:           ri.run.ProwJobID,
			ProwJobRunRelease:   models.ReleasePresubmits,
			ProwJobRunTimestamp: ri.run.Timestamp,
			TestID:              installTestID,
			SuiteID:             &suite.ID,
			Status:              int(v1.TestStatusFailure),
			Duration:            5.0,
			CreatedAt:           ri.run.Timestamp,
		}
		if err := dbc.DB.Create(&failResult).Error; err != nil {
			return fmt.Errorf("failed to create failure ProwJobRunTest: %w", err)
		}

		// Add output for the first failure only
		if ri.prIdx == 0 && ri.run.Timestamp.Equal(runs[0].run.Timestamp) {
			output := models.ProwJobRunTestOutput{
				ProwJobRunTestID:        failResult.ID,
				Output:                  "Expected install to succeed but got timeout after 30m",
				ProwJobRunTestTimestamp: ri.run.Timestamp,
				ProwJobRunTestRelease:   models.ReleasePresubmits,
			}
			if err := dbc.DB.Create(&output).Error; err != nil {
				return fmt.Errorf("failed to create ProwJobRunTestOutput: %w", err)
			}
		}

		// Success result for network test
		successResult := models.ProwJobRunTest{
			ProwJobRunID:        ri.run.ID,
			ProwJobID:           ri.run.ProwJobID,
			ProwJobRunRelease:   models.ReleasePresubmits,
			ProwJobRunTimestamp: ri.run.Timestamp,
			TestID:              networkTestID,
			SuiteID:             &suite.ID,
			Status:              int(v1.TestStatusSuccess),
			Duration:            3.0,
			CreatedAt:           ri.run.Timestamp,
		}
		if err := dbc.DB.Create(&successResult).Error; err != nil {
			return fmt.Errorf("failed to create success ProwJobRunTest: %w", err)
		}

		// Success result for install test (used by include_successes=install e2e test)
		installSuccessResult := models.ProwJobRunTest{
			ProwJobRunID:        ri.run.ID,
			ProwJobID:           ri.run.ProwJobID,
			ProwJobRunRelease:   models.ReleasePresubmits,
			ProwJobRunTimestamp: ri.run.Timestamp,
			TestID:              installTestID,
			SuiteID:             &suite.ID,
			Status:              int(v1.TestStatusSuccess),
			Duration:            2.0,
			CreatedAt:           ri.run.Timestamp,
		}
		if err := dbc.DB.Create(&installSuccessResult).Error; err != nil {
			return fmt.Errorf("failed to create install success ProwJobRunTest: %w", err)
		}

		// Flake result for install test
		flakeResult := models.ProwJobRunTest{
			ProwJobRunID:        ri.run.ID,
			ProwJobID:           ri.run.ProwJobID,
			ProwJobRunRelease:   models.ReleasePresubmits,
			ProwJobRunTimestamp: ri.run.Timestamp,
			TestID:              installTestID,
			SuiteID:             &suite.ID,
			Status:              int(v1.TestStatusFlake),
			Duration:            4.0,
			CreatedAt:           ri.run.Timestamp,
		}
		if err := dbc.DB.Create(&flakeResult).Error; err != nil {
			return fmt.Errorf("failed to create flake ProwJobRunTest: %w", err)
		}
	}

	log.Infof("Created presubmit seed data: %d jobs, %d PRs, %d runs", len(presubmitJobs), len(prs), len(runs))
	return nil
}

// syntheticViewsFile is the seed views file, relative to the repository root.
const syntheticViewsFile = "config/seed-views.yaml"

// seededInfraRuns is the number of extra runs per job that fail on infrastructure rather than tests.
const seededInfraRuns int = 2

// variantMapToArray converts a variant map to a pq.StringArray.
func variantMapToArray(m map[string]string) pq.StringArray {
	result := make([]string, 0, len(m))
	for k, v := range m {
		result = append(result, k+":"+v)
	}
	sort.Strings(result)
	return result
}

func createTestSuite(dbc *db.DB, name string) error {
	suite := models.Suite{
		Name: name,
	}

	var existingSuite models.Suite
	if err := dbc.DB.Where("name = ?", suite.Name).FirstOrCreate(&existingSuite, suite).Error; err != nil {
		return fmt.Errorf("failed to create or find Suite %s: %v", suite.Name, err)
	}

	return nil
}

func createLabelsAndSymptoms(dbc *db.DB) error {
	metadata := jobrunscan.Metadata{
		CreatedBy: "seed-data",
		UpdatedBy: "seed-data",
	}

	labels := []jobrunscan.Label{
		{
			LabelContent: jobrunscan.LabelContent{
				ID:          "InfraFailure",
				LabelTitle:  "Infrastructure failure: omit job from CR",
				Explanation: "Job failed due to **infrastructure issues** not related to product code.",
			},
			Metadata: metadata,
		},
		{
			LabelContent: jobrunscan.LabelContent{
				ID:          "ClusterDNSFlake",
				LabelTitle:  "Cluster DNS resolution failure(s)",
				Explanation: "Job experienced DNS resolution timeouts in the cluster.",
				Bugs:        pq.StringArray{"OCPBUGS-40002"},
			},
			Metadata: metadata,
		},
		{
			LabelContent: jobrunscan.LabelContent{
				ID:          "ClusterInstallTimeout",
				LabelTitle:  "Cluster install timeout",
				Explanation: "Cluster installation exceeded timeout threshold.",
				Bugs:        pq.StringArray{"OCPBUGS-40001"},
			},
			Metadata: metadata,
		},
		{
			LabelContent: jobrunscan.LabelContent{
				ID:          "IntervalFile",
				LabelTitle:  "Has interval file(s)",
				Explanation: "Job produced interval monitoring files.",
			},
			HideDisplayContexts: []string{jobrunscan.MetricsContext, jobrunscan.JAQOptsContext},
			Metadata:            metadata,
		},
		{
			LabelContent: jobrunscan.LabelContent{
				ID:          "APIServerTimeout",
				LabelTitle:  "API server timeout",
				Explanation: "Requests to the API server timed out.",
			},
			Metadata: metadata,
		},
	}

	for _, label := range labels {
		var existing jobrunscan.Label
		if err := dbc.DB.
			Where("id = ?", label.ID).
			Attrs(label).
			Assign(map[string]any{"bugs": label.Bugs}).
			FirstOrCreate(&existing).Error; err != nil {
			return fmt.Errorf("failed to create or update label %s: %w", label.ID, err)
		}
	}

	symptoms := []jobrunscan.Symptom{
		{
			SymptomContent: jobrunscan.SymptomContent{
				ID:          "DNSTimeoutSymptom",
				Summary:     "Cluster DNS resolution failures detected",
				MatcherType: jobrunscan.MatcherTypeString,
				FilePattern: "**/e2e-timelines/**/*.json",
				MatchString: "dial tcp",
				LabelIDs:    []string{"ClusterDNSFlake"},
			},
			Metadata: metadata,
		},
		{
			SymptomContent: jobrunscan.SymptomContent{
				ID:          "InstallTimeoutSymptom",
				Summary:     "Cluster install timeout detected",
				MatcherType: jobrunscan.MatcherTypeRegex,
				FilePattern: "**/build-log.txt",
				MatchString: "timeout waiting for.*install",
				LabelIDs:    []string{"ClusterInstallTimeout"},
			},
			Metadata: metadata,
		},
		{
			SymptomContent: jobrunscan.SymptomContent{
				ID:          "HasIntervalsSymptom",
				Summary:     "Has interval file(s)",
				MatcherType: jobrunscan.MatcherTypeFile,
				FilePattern: "**/intervals*.json",
				MatchString: "",
				LabelIDs:    []string{"IntervalFile"},
			},
			Metadata: metadata,
		},
		{
			SymptomContent: jobrunscan.SymptomContent{
				ID:          "APITimeoutSymptom",
				Summary:     "API server timeouts detected",
				MatcherType: jobrunscan.MatcherTypeString,
				FilePattern: "**/build-log.txt",
				MatchString: "context deadline exceeded",
				LabelIDs:    []string{"APIServerTimeout"},
			},
			Metadata: metadata,
		},
	}

	for _, symptom := range symptoms {
		var existing jobrunscan.Symptom
		if err := dbc.DB.Where("id = ?", symptom.ID).FirstOrCreate(&existing, symptom).Error; err != nil {
			return fmt.Errorf("failed to create or find symptom %s: %v", symptom.ID, err)
		}
	}

	return nil
}

func seedFeatureGates(dbc *db.DB) error {
	featureGates := []models.FeatureGate{
		{Release: "4.22", Topology: "SelfManagedHA", FeatureSet: "TechPreviewNoUpgrade", FeatureGate: "NetworkSegmentation", Status: "enabled"},
		{Release: "4.22", Topology: "SelfManagedHA", FeatureSet: "TechPreviewNoUpgrade", FeatureGate: "AWSDualStackInstall", Status: "enabled"},
		{Release: "4.22", Topology: "SelfManagedHA", FeatureSet: "TechPreviewNoUpgrade", FeatureGate: "UnpromotedTestGate", Status: "enabled"},
		{Release: "4.22", Topology: "SelfManagedHA", FeatureSet: "Default", FeatureGate: "PromotedTestGate", Status: "enabled"},
	}

	for _, fg := range featureGates {
		var existing models.FeatureGate
		if err := dbc.DB.Where(
			"release = ? AND topology = ? AND feature_set = ? AND feature_gate = ?",
			fg.Release, fg.Topology, fg.FeatureSet, fg.FeatureGate,
		).FirstOrCreate(&existing, fg).Error; err != nil {
			return fmt.Errorf("failed to create feature gate %s/%s: %w", fg.Release, fg.FeatureGate, err)
		}
	}
	log.Infof("Created %d feature gate records", len(featureGates))
	return nil
}

func seedReleasePayloads(dbc *db.DB, clock seedClock) error {
	type payloadDef struct {
		release    string
		stream     string
		arch       string
		phase      string
		daysBefore int
	}

	payloads := []payloadDef{
		{release: "4.22", stream: "nightly", arch: "amd64", phase: "Accepted", daysBefore: 1},
		{release: "4.22", stream: "nightly", arch: "amd64", phase: "Rejected", daysBefore: 2},
		{release: "4.22", stream: "ci", arch: "amd64", phase: "Accepted", daysBefore: 1},
		{release: "4.21", stream: "nightly", arch: "amd64", phase: "Accepted", daysBefore: 35},
		{release: "4.21", stream: "nightly", arch: "amd64", phase: "Rejected", daysBefore: 36},
		{release: "4.21", stream: "ci", arch: "amd64", phase: "Accepted", daysBefore: 35},
	}

	now := clock.now.Truncate(time.Hour)
	var tagCount int

	// Process oldest-first so we build a correct previous-accepted chain per stream.
	sort.SliceStable(payloads, func(a, b int) bool {
		return payloads[a].daysBefore > payloads[b].daysBefore
	})
	lastAccepted := map[string]string{} // "release/stream" -> tag name
	for i := range payloads {
		pd := payloads[i]
		releaseTime := now.AddDate(0, 0, -pd.daysBefore)
		tagName := fmt.Sprintf("%s.0-0.%s-%s", pd.release, pd.stream, releaseTime.Format("2006-01-02-150405"))
		streamKey := pd.release + "/" + pd.stream
		prevTagName := lastAccepted[streamKey]

		tag := models.ReleaseTag{
			ReleaseTag:         tagName,
			Release:            pd.release,
			Stream:             pd.stream,
			Architecture:       pd.arch,
			Phase:              pd.phase,
			ReleaseTime:        releaseTime,
			PreviousReleaseTag: prevTagName,
			KubernetesVersion:  "1.31.0",
			CurrentOSVersion:   "418.94.202501011234-0",
		}
		if pd.phase == "Rejected" {
			tag.RejectReason = "TestFailure"
			tag.RejectReasonNote = "Synthetic seed data: simulated test failure"
			tag.RejectReasons = pq.StringArray{"TestFailure"}
		}

		if err := dbc.DB.Create(&tag).Error; err != nil {
			return fmt.Errorf("failed to create release tag %s: %w", tagName, err)
		}
		if pd.phase == "Accepted" {
			lastAccepted[streamKey] = tagName
		}

		prDefs := []models.ReleasePullRequest{
			{
				URL:           fmt.Sprintf("https://github.com/openshift/origin/pull/%d", 50000+i*10),
				PullRequestID: fmt.Sprintf("%d", 50000+i*10),
				Name:          "origin",
				Description:   fmt.Sprintf("Synthetic PR for payload %s", tagName),
			},
			{
				URL:           fmt.Sprintf("https://github.com/openshift/installer/pull/%d", 60000+i*10),
				PullRequestID: fmt.Sprintf("%d", 60000+i*10),
				Name:          "installer",
				Description:   fmt.Sprintf("Installer change for payload %s", tagName),
			},
		}
		var prs []models.ReleasePullRequest
		for _, prDef := range prDefs {
			var existing models.ReleasePullRequest
			if err := dbc.DB.Where("url = ? AND name = ?", prDef.URL, prDef.Name).FirstOrCreate(&existing, prDef).Error; err != nil {
				return fmt.Errorf("failed to create release pull request: %w", err)
			}
			prs = append(prs, existing)
		}
		if err := dbc.DB.Model(&tag).Association("PullRequests").Append(prs); err != nil {
			return fmt.Errorf("failed to associate pull requests with tag %s: %w", tagName, err)
		}

		repos := []models.ReleaseRepository{
			{
				Name:         "origin",
				ReleaseTagID: fmt.Sprintf("%d", tag.ID),
				Head:         fmt.Sprintf("abc%04x", i*100+1),
				DiffURL:      fmt.Sprintf("https://github.com/openshift/origin/compare/prev...abc%04x", i*100+1),
			},
			{
				Name:         "installer",
				ReleaseTagID: fmt.Sprintf("%d", tag.ID),
				Head:         fmt.Sprintf("def%04x", i*100+2),
				DiffURL:      fmt.Sprintf("https://github.com/openshift/installer/compare/prev...def%04x", i*100+2),
			},
		}
		for j := range repos {
			if err := dbc.DB.Create(&repos[j]).Error; err != nil {
				return fmt.Errorf("failed to create release repository: %w", err)
			}
		}

		jobRunDefs := []struct {
			jobName string
			state   string
			kind    string
		}{
			{
				jobName: fmt.Sprintf("periodic-ci-openshift-release-master-ci-%s-e2e-aws-ovn-amd64", pd.release),
				state:   "success",
				kind:    "blocking",
			},
			{
				jobName: fmt.Sprintf("periodic-ci-openshift-release-master-ci-%s-e2e-gcp-ovn-amd64", pd.release),
				state:   "success",
				kind:    "blocking",
			},
		}
		if pd.phase == "Rejected" {
			jobRunDefs[1].state = "failure"
		}

		for k, jrd := range jobRunDefs {
			jobRun := models.ReleaseJobRun{
				ReleaseTagID:   fmt.Sprintf("%d", tag.ID),
				Name:           uint(90000 + i*100 + k),
				JobName:        jrd.jobName,
				Kind:           jrd.kind,
				State:          jrd.state,
				TransitionTime: releaseTime.Add(time.Duration(k) * time.Hour),
				URL:            fmt.Sprintf("https://prow.ci.openshift.org/view/gs/test-platform-results-public/logs/%s/%d", jrd.jobName, 90000+i*100+k),
			}
			if err := dbc.DB.Create(&jobRun).Error; err != nil {
				return fmt.Errorf("failed to create release job run: %w", err)
			}
		}

		tagCount++
	}

	log.WithField("tags", tagCount).Info("Created release payload tags with associated data")
	return nil
}

func seedRegressionJobRuns(dbc *db.DB, clock seedClock) error {
	var regressions []models.TestRegression
	if err := dbc.DB.Where("closed IS NULL").Find(&regressions).Error; err != nil {
		return fmt.Errorf("failed to find open regressions: %w", err)
	}

	created := 0
	for _, reg := range regressions {
		var test models.Test
		if err := dbc.DB.Where("name = ?", reg.TestName).First(&test).Error; err != nil {
			log.WithField("test", reg.TestName).Debug("test not found, skipping job run seeding")
			continue
		}

		type failedRunInfo struct {
			ProwJobRunID uint           `gorm:"column:prow_job_run_id"`
			ProwJobName  string         `gorm:"column:prow_job_name"`
			Timestamp    time.Time      `gorm:"column:timestamp"`
			Labels       pq.StringArray `gorm:"column:labels;type:text[]"`
		}
		var failedRuns []failedRunInfo
		start, end := clock.window(reg.Release)
		if err := dbc.DB.Raw(`
			SELECT DISTINCT pjr.id AS prow_job_run_id, pj.name AS prow_job_name,
			       pjr.timestamp, pjr.labels
			FROM prow_job_run_tests pjrt
			JOIN prow_job_runs pjr ON pjr.id = pjrt.prow_job_run_id
			 AND pjr.prow_job_release = pjrt.prow_job_run_release
			 AND pjr.timestamp = pjrt.prow_job_run_timestamp
			JOIN prow_jobs pj ON pj.id = pjrt.prow_job_id
			WHERE pjrt.test_id = ? AND pjrt.status = ?
			 AND pjrt.prow_job_run_release = ?
			 AND pjrt.prow_job_run_timestamp >= ? AND pjrt.prow_job_run_timestamp < ?
			ORDER BY pjr.id
			LIMIT 10
		`, test.ID, int(v1.TestStatusFailure), reg.Release, start, end).Scan(&failedRuns).Error; err != nil {
			return fmt.Errorf("querying failed runs for %q: %w", reg.TestName, err)
		}

		for _, fr := range failedRuns {
			rjr := models.RegressionJobRun{
				RegressionID: reg.ID,
				ProwJobRunID: fmt.Sprintf("%d", fr.ProwJobRunID),
				ProwJobName:  fr.ProwJobName,
				StartTime:    fr.Timestamp,
				TestFailed:   true,
				TestFailures: 1,
				JobLabels:    fr.Labels,
			}
			if err := dbc.DB.Create(&rjr).Error; err != nil {
				return fmt.Errorf("creating regression job run: %w", err)
			}
			created++
		}
	}

	log.WithField("count", created).Info("Created regression job run records")
	return nil
}

func seedBugsAndTriages(dbc *db.DB, clock seedClock) error {
	var installTest, networkTest, etcdTest, memoryTest models.Test
	if err := dbc.DB.Where("name = ?", "install should succeed: overall").First(&installTest).Error; err != nil {
		return fmt.Errorf("failed to find install test: %w", err)
	}
	if err := dbc.DB.Where("name = ?", "[sig-network] Services should serve endpoints on same port and different protocol").First(&networkTest).Error; err != nil {
		return fmt.Errorf("failed to find network test: %w", err)
	}
	if err := dbc.DB.Where("name = ?", "[sig-etcd] etcd leader changes are not excessive").First(&etcdTest).Error; err != nil {
		return fmt.Errorf("failed to find etcd test: %w", err)
	}
	if err := dbc.DB.Where("name = ?", "[sig-node] Memory management should handle large allocations").First(&memoryTest).Error; err != nil {
		return fmt.Errorf("failed to find memory test: %w", err)
	}

	var awsJob models.ProwJob
	if err := dbc.DB.Where("name = ?", fmt.Sprintf(awsAmd64Parallel, "4.22")).First(&awsJob).Error; err != nil {
		return fmt.Errorf("failed to find aws job: %w", err)
	}

	now := clock.now
	bugs := []models.Bug{
		{
			Key:             "OCPBUGS-40001",
			Status:          "New",
			LastChangeTime:  now.AddDate(0, 0, -2),
			Summary:         "Install test fails intermittently on AWS",
			AffectsVersions: pq.StringArray{"4.22"},
			TargetVersions:  pq.StringArray{"4.22"},
			Components:      pq.StringArray{"Installer"},
			Labels:          pq.StringArray{"ci-test-failure"},
			URL:             "https://redhat.atlassian.net/browse/OCPBUGS-40001",
			Tests:           []models.Test{installTest},
		},
		{
			Key:             "OCPBUGS-40002",
			Status:          "Assigned",
			LastChangeTime:  now.AddDate(0, 0, -5),
			Summary:         "Network service endpoint routing unreliable",
			AffectsVersions: pq.StringArray{"4.22"},
			TargetVersions:  pq.StringArray{"4.22"},
			Components:      pq.StringArray{"Networking"},
			Labels:          pq.StringArray{"ci-test-failure"},
			URL:             "https://redhat.atlassian.net/browse/OCPBUGS-40002",
			Tests:           []models.Test{networkTest},
		},
		{
			Key:             "OCPBUGS-40003",
			Status:          "Closed",
			LastChangeTime:  now.AddDate(0, 0, -10),
			Summary:         "Resolved: etcd leader election stabilized",
			AffectsVersions: pq.StringArray{"4.21", "4.22"},
			FixVersions:     pq.StringArray{"4.22"},
			TargetVersions:  pq.StringArray{"4.22"},
			Components:      pq.StringArray{"etcd"},
			Labels:          pq.StringArray{"ci-test-failure"},
			URL:             "https://redhat.atlassian.net/browse/OCPBUGS-40003",
			Tests:           []models.Test{etcdTest},
			Jobs:            []models.ProwJob{awsJob},
		},
		{
			Key:             "OCPBUGS-40004",
			Status:          "New",
			LastChangeTime:  now.AddDate(0, 0, -1),
			Summary:         "Critical: etcd leader changes block release",
			AffectsVersions: pq.StringArray{"4.22"},
			TargetVersions:  pq.StringArray{"4.22"},
			Components:      pq.StringArray{"etcd"},
			Labels:          pq.StringArray{"release-blocker"},
			URL:             "https://redhat.atlassian.net/browse/OCPBUGS-40004",
			ReleaseBlocker:  "Accepted",
			Tests:           []models.Test{etcdTest},
		},
		{
			Key:             "OCPBUGS-40005",
			Status:          "New",
			LastChangeTime:  now.AddDate(0, 0, -1),
			Summary:         "arm64 memory allocation regression",
			AffectsVersions: pq.StringArray{"4.22"},
			TargetVersions:  pq.StringArray{"4.22"},
			Components:      pq.StringArray{"Node"},
			Labels:          pq.StringArray{"ci-test-failure"},
			URL:             "https://redhat.atlassian.net/browse/OCPBUGS-40005",
			Tests:           []models.Test{memoryTest},
		},
	}

	for i := range bugs {
		if err := dbc.DB.Create(&bugs[i]).Error; err != nil {
			return fmt.Errorf("failed to create bug %s: %w", bugs[i].Key, err)
		}
	}
	log.WithField("count", len(bugs)).Info("Created bug records")

	// Look up regressions by test name for deterministic triage associations.
	regressionsByTest := map[string][]models.TestRegression{}
	var allRegressions []models.TestRegression
	if err := dbc.DB.Where("release = ? AND closed IS NULL", "4.22").Order("id").Find(&allRegressions).Error; err != nil {
		return fmt.Errorf("failed to find regressions: %w", err)
	}
	for _, r := range allRegressions {
		regressionsByTest[r.TestName] = append(regressionsByTest[r.TestName], r)
	}

	triageDB := dbc.DB.WithContext(context.WithValue(context.Background(), models.CurrentUserKey, "seed-data"))

	// Triage 1: network test regression (single view)
	if regs, ok := regressionsByTest["[sig-network] Services should serve endpoints on same port and different protocol"]; ok && len(regs) > 0 {
		triage := models.Triage{
			URL:         networkTriageURL,
			Description: "Network endpoint regression under investigation",
			Type:        models.TriageTypeCIInfra,
			BugID:       &bugs[1].ID,
			Regressions: []models.TestRegression{regs[0]},
		}
		if err := triageDB.Create(&triage).Error; err != nil {
			return fmt.Errorf("failed to create network triage: %w", err)
		}
	}

	// Triage 2: etcd test regression (single view)
	if regs, ok := regressionsByTest["[sig-etcd] etcd leader changes are not excessive"]; ok && len(regs) > 0 {
		triage := models.Triage{
			URL:         "https://redhat.atlassian.net/browse/OCPBUGS-40003",
			Description: "Etcd leader changes causing instability",
			Type:        models.TriageTypeProduct,
			BugID:       &bugs[2].ID,
			Regressions: []models.TestRegression{regs[0]},
		}
		if err := triageDB.Create(&triage).Error; err != nil {
			return fmt.Errorf("failed to create etcd triage: %w", err)
		}
	}

	// Triage 3: memory allocation regression spanning multiple views.
	// This test has regressions in both the main view (arm64 variant regressed 4.21->4.22)
	// and the cross-compare view (arm64 vs amd64).
	if regs, ok := regressionsByTest["[sig-node] Memory management should handle large allocations"]; ok && len(regs) > 0 {
		triage := models.Triage{
			URL:         "https://redhat.atlassian.net/browse/OCPBUGS-40005",
			Description: "arm64 memory allocation regression across views",
			Type:        models.TriageTypeProduct,
			BugID:       &bugs[4].ID,
			Regressions: regs, // links all regressions for this test (main + cross-compare)
		}
		if err := triageDB.Create(&triage).Error; err != nil {
			return fmt.Errorf("failed to create multi-view triage: %w", err)
		}
	}

	// Note: "[sig-node] Memory management should handle large deallocations" is intentionally
	// left untriaged so it appears as a potential match for the allocations triage above
	// (similar name with Levenshtein distance of 2, overlapping job runs).

	return nil
}

// networkTriageURL identifies the seeded triage of the network endpoint regression. It also holds
// the seeded historical regressions, so the triage list leads to them.
const networkTriageURL = "https://redhat.atlassian.net/browse/OCPBUGS-40002"

// historicalRegressionSeed describes a closed regression the seed creates so triage pages show
// historical test details links that resolve to real seeded runs. Each seed targets a test that is
// not regressed in the current report, so regression tracking never matches and reopens it, and
// gives it extra failing runs in the historical failure window so its historical report shows it
// regressed.
type historicalRegressionSeed struct {
	testID      string
	jobTemplate string
	// views are the seed views the regression was tracked in; each gets a closed association.
	views []string
	// failing are the test's results in the historical failure window, regressed against the basis.
	failing testCount
}

// historicalRegressionSeeds include a regression tracked in two views, so it gets one historical
// link per view.
var historicalRegressionSeeds = []historicalRegressionSeed{
	{testID: "test-not-significant", jobTemplate: gcpAmd64Parallel, views: []string{"4.22-main", "4.22-gcp-only"}, failing: testCount{60, 45, 0}},
	{testID: "test-significant-improvement", jobTemplate: awsAmd64Parallel, views: []string{"4.22-main"}, failing: testCount{60, 30, 0}},
}

// historicalFailureDays is how long the seeded historical regressions were failing.
const historicalFailureDays = 5

// historicalFailureGapDays separates the historical failure window from the current sample window. A
// historical report's sample window ends at the UTC midnight after the last failure, so the gap keeps
// the current sample runs, where the test passes, out of it under any rounding.
const historicalFailureGapDays = 2

// historicalFailureWindow returns when the seeded historical regressions were failing: a span of
// sample release runs that ends historicalFailureGapDays before the current sample window starts.
// The seeded historical regressions are therefore in the sample release, so they follow the seed
// views when those move to a new release.
// It is short enough that a historical report's sample window, which starts seven days before the
// last failure's date, covers all of it.
func (c seedClock) historicalFailureWindow() (start, end time.Time) {
	end = c.sample.Start.AddDate(0, 0, -historicalFailureGapDays)
	return end.AddDate(0, 0, -historicalFailureDays), end
}

// seedHistoricalRegressionRuns creates the failing runs behind the seeded historical regressions:
// runs of each seed's job in the historical failure window, recording only the seeded tests. It runs
// with the bulk run seeding so the materialized views and cumulative summaries include these runs.
func seedHistoricalRegressionRuns(dbc *db.DB, clock seedClock, suite *models.Suite, testIDsByName map[string]uint) (int, int, error) {
	failStart, failEnd := clock.historicalFailureWindow()

	var jobTemplates []string
	resultsByJob := map[string][]seededTestResults{}
	runCounts := map[string]int{}
	for _, seed := range historicalRegressionSeeds {
		spec, ok := findSyntheticTest(seed.testID)
		if !ok {
			return 0, 0, fmt.Errorf("historical regression seed references unknown test %s", seed.testID)
		}
		if _, ok := resultsByJob[seed.jobTemplate]; !ok {
			jobTemplates = append(jobTemplates, seed.jobTemplate)
		}
		resultsByJob[seed.jobTemplate] = append(resultsByJob[seed.jobTemplate], seededTestResults{testName: spec.testName, counts: seed.failing})
		runCounts[seed.jobTemplate] = max(runCounts[seed.jobTemplate], seed.failing.total)
	}

	totalRuns, totalResults := 0, 0
	for _, jobTemplate := range jobTemplates {
		jobName := fmt.Sprintf(jobTemplate, clock.sample.Name)
		var prowJob models.ProwJob
		if err := dbc.DB.Where("name = ?", jobName).First(&prowJob).Error; err != nil {
			return 0, 0, fmt.Errorf("failed to find ProwJob %s: %w", jobName, err)
		}
		runs, results, err := seedRunsForJob(dbc, suite, prowJob, failStart, failEnd, runCounts[jobTemplate], resultsByJob[jobTemplate], testIDsByName)
		if err != nil {
			return 0, 0, fmt.Errorf("seeding historical regression runs for %s: %w", jobName, err)
		}
		totalRuns += runs
		totalResults += results
	}
	return totalRuns, totalResults, nil
}

// seedHistoricalRegressions creates closed regressions with recorded last failures and closed view
// associations and adds them to the network triage, which also has an active regression, so the
// historical regression links and notice can be exercised from the triage list against a freshly
// seeded database. It runs after syncRegressions so the sync never sees these records.
func seedHistoricalRegressions(dbc *db.DB, clock seedClock, views apitype.SippyViews) error {
	var triage models.Triage
	if err := dbc.DB.Where("url = ?", networkTriageURL).First(&triage).Error; err != nil {
		return fmt.Errorf("finding triage %s for historical regressions: %w", networkTriageURL, err)
	}

	release := clock.sample.Name
	opened, closed := clock.historicalFailureWindow()
	links := make([]map[string]any, 0, len(historicalRegressionSeeds))
	for _, seed := range historicalRegressionSeeds {
		spec, ok := findSyntheticTest(seed.testID)
		if !ok {
			return fmt.Errorf("historical regression seed references unknown test %s", seed.testID)
		}
		jobName := fmt.Sprintf(seed.jobTemplate, release)
		lastFailure, err := latestSeededFailure(dbc, spec.testName, jobName, release, opened, closed)
		if err != nil {
			return err
		}
		reg, err := buildHistoricalRegression(seed, spec, views, release, opened, lastFailure, closed)
		if err != nil {
			return err
		}
		if err := dbc.DB.Create(&reg).Error; err != nil {
			return fmt.Errorf("creating historical regression for %s: %w", seed.testID, err)
		}
		// GORM omits the zero-value Active=false on insert, so the column default (true) would leave
		// the closed associations looking active.
		if err := dbc.DB.Model(&models.RegressionView{}).Where("test_regression_id = ?", reg.ID).
			Update("active", false).Error; err != nil {
			return fmt.Errorf("closing view associations of historical regression %d: %w", reg.ID, err)
		}
		links = append(links, map[string]any{"triage_id": triage.ID, "test_regression_id": reg.ID})
	}

	// Insert the join rows directly: appending through the triage association would upsert the
	// regressions and run the triage audit hooks for what is only a new link.
	if err := dbc.DB.Table("triage_regressions").Create(&links).Error; err != nil {
		return fmt.Errorf("adding historical regressions to triage %d: %w", triage.ID, err)
	}

	log.WithField("triageID", triage.ID).WithField("regressions", len(links)).
		Info("Created historical regressions")
	return nil
}

// buildHistoricalRegression returns the closed regression record for seed in release, the seed
// sample release. Its variants are the seed job's variants limited to the first view's DB grouping,
// matching what regression tracking records for a report row; its base release is that view's; and
// every view association is closed when the regression closed.
func buildHistoricalRegression(seed historicalRegressionSeed, spec syntheticTestSpec, views apitype.SippyViews, release string, opened, lastFailure, closed time.Time) (models.TestRegression, error) {
	if len(seed.views) == 0 {
		return models.TestRegression{}, fmt.Errorf("historical regression seed %s has no views", seed.testID)
	}
	job, ok := findSyntheticJob(seed.jobTemplate)
	if !ok {
		return models.TestRegression{}, fmt.Errorf("historical regression seed %s references unknown job %s", seed.testID, seed.jobTemplate)
	}
	if len(spec.capabilities) == 0 {
		return models.TestRegression{}, fmt.Errorf("synthetic test %s has no capability", spec.testID)
	}
	// Flakes count toward success, matching seededTestStatus.
	failures := seed.failing.total - seed.failing.success
	if failures <= 0 {
		return models.TestRegression{}, fmt.Errorf("historical regression seed %s has no failures", seed.testID)
	}

	var dbGroupBy sets.Set[string]
	var baseRelease string
	regViews := make([]models.RegressionView, 0, len(seed.views))
	for i, name := range seed.views {
		view, ok := componentreadiness.FindViewByName(name, views.ComponentReadiness)
		if !ok {
			return models.TestRegression{}, fmt.Errorf("historical regression seed %s references unknown view %s", seed.testID, name)
		}
		if i == 0 {
			dbGroupBy = view.VariantOptions.DBGroupBy
			baseRelease = view.BaseRelease.Name
		}
		regViews = append(regViews, models.RegressionView{
			ViewName: name,
			Active:   false,
			OpenedAt: opened,
			ClosedAt: sql.NullTime{Valid: true, Time: closed},
		})
	}

	grouped := make(map[string]string, len(job.variants))
	for k, v := range job.variants {
		if dbGroupBy.Has(k) {
			grouped[k] = v
		}
	}
	variants := utils.VariantsMapToStringSlice(grouped)
	sort.Strings(variants)

	return models.TestRegression{
		Release:     release,
		BaseRelease: baseRelease,
		Component:   spec.component,
		Capability:  spec.capabilities[0],
		TestID:      spec.testID,
		TestName:    spec.testName,
		Variants:    variants,
		Opened:      opened,
		Closed:      sql.NullTime{Valid: true, Time: closed},
		LastFailure: sql.NullTime{Valid: true, Time: lastFailure},
		MaxFailures: failures,
		Views:       regViews,
	}, nil
}

// findSyntheticTest returns the synthetic test spec with the given test ID.
func findSyntheticTest(testID string) (syntheticTestSpec, bool) {
	for _, spec := range syntheticTests {
		if spec.testID == testID {
			return spec, true
		}
	}
	return syntheticTestSpec{}, false
}

// findSyntheticJob returns the synthetic job definition with the given name template.
func findSyntheticJob(nameTemplate string) (syntheticJobDef, bool) {
	for _, job := range syntheticJobs {
		if job.nameTemplate == nameTemplate {
			return job, true
		}
	}
	return syntheticJobDef{}, false
}

// latestSeededFailure returns the timestamp of the latest seeded failure of testName in jobName
// within [start, end), which a historical regression records as its last failure.
func latestSeededFailure(dbc *db.DB, testName, jobName, release string, start, end time.Time) (time.Time, error) {
	var last sql.NullTime
	if err := dbc.DB.Raw(`
		SELECT MAX(pjrt.prow_job_run_timestamp)
		FROM prow_job_run_tests pjrt
		JOIN tests t ON t.id = pjrt.test_id
		JOIN prow_jobs pj ON pj.id = pjrt.prow_job_id
		WHERE t.name = ? AND pj.name = ? AND pjrt.status = ?
		 AND pjrt.prow_job_run_release = ?
		 AND pjrt.prow_job_run_timestamp >= ? AND pjrt.prow_job_run_timestamp < ?
	`, testName, jobName, int(v1.TestStatusFailure), release, start, end).Scan(&last).Error; err != nil {
		return time.Time{}, fmt.Errorf("querying latest failure of %q in %s: %w", testName, jobName, err)
	}
	if !last.Valid {
		return time.Time{}, fmt.Errorf("no seeded failure of %q in %s between %s and %s", testName, jobName, start, end)
	}
	return last.Time.UTC(), nil
}

// seedJobRunLabels gives synthetic failed runs labels for exercising label displays.
func seedJobRunLabels(dbc *db.DB, clock seedClock) error {
	// Apply labels to some failed job runs (for label display on job runs)
	var jobRuns []models.ProwJobRun
	start, end := clock.window("4.22")
	if err := dbc.DB.
		Joins("JOIN prow_jobs ON prow_jobs.id = prow_job_runs.prow_job_id").
		Where("prow_job_runs.prow_job_release = ? AND prow_job_runs.timestamp >= ? AND prow_job_runs.timestamp < ? AND prow_job_runs.failed = true", "4.22", start, end).
		Order("prow_job_runs.id").
		Limit(4).
		Find(&jobRuns).Error; err != nil {
		return fmt.Errorf("failed to find failed job runs: %w", err)
	}

	labelAssignments := []pq.StringArray{
		{"ClusterDNSFlake", "InfraFailure"},
		{"ClusterInstallTimeout"},
		{"APIServerTimeout"},
	}
	labeled := 0
	for idx, labels := range labelAssignments {
		if idx >= len(jobRuns) {
			break
		}
		merged := sets.New[string](jobRuns[idx].Labels...).Insert(labels...)
		if err := dbc.DB.Model(&models.ProwJobRun{}).
			Where("id = ? AND prow_job_release = ? AND timestamp = ?", jobRuns[idx].ID, jobRuns[idx].ProwJobRelease, jobRuns[idx].Timestamp).
			Update("labels", pq.StringArray(sets.List(merged))).Error; err != nil {
			return fmt.Errorf("failed to update job run labels: %w", err)
		}
		labeled++
	}
	log.WithField("count", labeled).Info("Applied labels to failed job runs")

	return nil
}

func seedTestOutputsForPeriodicJobs(dbc *db.DB, clock seedClock) error {
	type outputSpec struct {
		testName string
		release  string
		output   string
	}

	specs := []outputSpec{
		{
			testName: "[sig-network] Services should serve endpoints on same port and different protocol",
			release:  "4.22",
			output:   "error: timed out waiting for the condition: service endpoint was not reachable within 30s",
		},
		{
			testName: "[sig-etcd] etcd leader changes are not excessive",
			release:  "4.22",
			output:   "fail: etcd leader changed 15 times in 10 minutes, threshold is 5",
		},
		{
			testName: "install should succeed: overall",
			release:  "4.22",
			output:   "error: cluster install did not complete within 45m: context deadline exceeded",
		},
		{
			testName: "[sig-scheduling] Scheduler should spread pods evenly",
			release:  "4.22",
			output:   "expected pods to be evenly distributed across 3 nodes, got distribution [5, 1, 0]",
		},
	}

	created := 0
	for _, spec := range specs {
		var testResults []models.ProwJobRunTest
		start, end := clock.window(spec.release)
		if err := dbc.DB.
			Joins("JOIN prow_jobs ON prow_jobs.id = prow_job_run_tests.prow_job_id").
			Where("prow_job_run_tests.status = ? AND prow_job_run_tests.test_id = (SELECT id FROM tests WHERE name = ?) AND prow_job_run_tests.prow_job_run_release = ? AND prow_job_run_tests.prow_job_run_timestamp >= ? AND prow_job_run_tests.prow_job_run_timestamp < ? AND prow_jobs.kind = ?",
				int(v1.TestStatusFailure), spec.testName, spec.release, start, end, "periodic").
			Order("prow_job_run_tests.id").
			Limit(2).
			Find(&testResults).Error; err != nil {
			return fmt.Errorf("querying failed results for %q: %w", spec.testName, err)
		}
		if len(testResults) == 0 {
			log.WithField("test", spec.testName).WithField("release", spec.release).
				Warn("No failed periodic test results found, skipping output seeding")
			continue
		}

		for _, tr := range testResults {
			output := models.ProwJobRunTestOutput{
				ProwJobRunTestID:        tr.ID,
				Output:                  spec.output,
				ProwJobRunTestTimestamp: tr.ProwJobRunTimestamp,
				ProwJobRunTestRelease:   tr.ProwJobRunRelease,
			}
			if err := dbc.DB.Create(&output).Error; err != nil {
				return fmt.Errorf("failed to create test output for %s: %w", spec.testName, err)
			}
			created++
		}
	}

	log.WithField("count", created).Info("Created test output records for periodic jobs")
	return nil
}

// seedGARawTestData supplies synthetic GA counts where attached raw partitions
// do not cover the full window, then builds available snapshots.
func seedGARawTestData(dbc *db.DB) error {
	gaReleases, err := loadGASeedReleases(dbc)
	if err != nil {
		return err
	}
	if len(gaReleases) == 0 {
		log.Info("No GA releases found, skipping GA raw test data seeding")
		return nil
	}
	seedReleases := syntheticGASeedReleases(gaReleases)
	if len(seedReleases) == 0 {
		log.Info("No synthetic GA releases found, skipping GA raw test data seeding")
		return nil
	}
	fixtureReleases, err := selectGAFixtureReleases(dbc, seedReleases)
	if err != nil {
		return err
	}
	rows, err := buildSyntheticGAFixtureRows(dbc, fixtureReleases)
	if err != nil {
		return err
	}
	if err := insertGAFixtureRows(dbc, rows); err != nil {
		return err
	}
	if err := markGAFixtureReleasesLoaded(dbc, fixtureReleases, rows); err != nil {
		return err
	}
	if err := refreshAvailableGASnapshots(dbc, seedReleases); err != nil {
		return err
	}

	log.WithField("rows", len(rows)).
		WithField("fixture_releases", len(fixtureReleases)).
		Info("Seeded GA raw test data")
	return nil
}

// loadGASeedReleases finds GA releases that are candidates for deterministic seed fixtures.
func loadGASeedReleases(dbc *db.DB) ([]models.ReleaseDefinition, error) {
	var gaReleases []models.ReleaseDefinition
	if err := dbc.DB.Where("ga_date IS NOT NULL AND ga_date < CURRENT_DATE").Find(&gaReleases).Error; err != nil {
		return nil, fmt.Errorf("querying GA releases: %w", err)
	}
	return gaReleases, nil
}

// syntheticGASeedReleases restricts database releases to the deterministic set this
// seed run creates, so imported releases cannot influence the seeded GA state.
func syntheticGASeedReleases(gaReleases []models.ReleaseDefinition) []models.ReleaseDefinition {
	synthetic := sets.New[string]()
	for _, release := range syntheticReleases {
		synthetic.Insert(release)
	}
	var seedReleases []models.ReleaseDefinition
	for _, rel := range gaReleases {
		if synthetic.Has(rel.Release) {
			seedReleases = append(seedReleases, rel)
		}
	}
	return seedReleases
}

// selectGAFixtureReleases retains releases without a complete, eligible raw GA window.
func selectGAFixtureReleases(dbc *db.DB, gaReleases []models.ReleaseDefinition) ([]models.ReleaseDefinition, error) {
	var fixtureReleases []models.ReleaseDefinition
	for _, rel := range gaReleases {
		if rel.GADate == nil {
			return nil, fmt.Errorf("release %s has nil GA date", rel.Release)
		}
		start := utils.GAWindowStart(*rel.GADate, 90).In(time.UTC)
		end := utils.GAWindowEnd(*rel.GADate).In(time.UTC)
		windowErr := db.CheckGARawWindow(dbc.DB, rel.Release, start, end)
		hasEligibleRows := true
		if windowErr == nil {
			var err error
			hasEligibleRows, err = hasEligibleGARawRows(dbc, rel.Release, start, end)
			if err != nil {
				return nil, err
			}
		}
		fixture, err := requiresGAFixture(windowErr, hasEligibleRows)
		if err != nil {
			return nil, fmt.Errorf("checking GA raw window for %s: %w", rel.Release, err)
		}
		if fixture {
			fixtureReleases = append(fixtureReleases, rel)
		}
	}
	return fixtureReleases, nil
}

// buildSyntheticGAFixtureRows constructs deterministic GA fixture rows while reusing suite, test, and job lookups.
func buildSyntheticGAFixtureRows(dbc *db.DB, fixtureReleases []models.ReleaseDefinition) ([]models.ProwGARawTestDatum, error) {
	testIDCache := make(map[string]uint)
	jobIDCache := make(map[string]uint)
	var suiteID uint

	var suite models.Suite
	if err := dbc.DB.Where("name = ?", "synthetic").First(&suite).Error; err != nil {
		if !stderrors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("looking up suite 'synthetic': %w", err)
		}
		log.Warn("Suite 'synthetic' not found, GA raw test data will use suite_id=0")
	} else {
		suiteID = suite.ID
	}

	var rows []models.ProwGARawTestDatum
	for _, rel := range fixtureReleases {
		for _, windowDays := range utils.GAWindows {
			for _, spec := range syntheticTests {
				testID, ok := testIDCache[spec.testName]
				if !ok {
					var test models.Test
					if err := dbc.DB.Where("name = ?", spec.testName).First(&test).Error; err != nil {
						if !stderrors.Is(err, gorm.ErrRecordNotFound) {
							return nil, fmt.Errorf("looking up test %q: %w", spec.testName, err)
						}
						continue
					}
					testID = test.ID
					testIDCache[spec.testName] = testID
				}

				for jobTemplate, releaseCounts := range spec.jobCounts {
					counts, ok := releaseCounts[rel.Release]
					if !ok {
						continue
					}
					jobName := fmt.Sprintf(jobTemplate, rel.Release)
					prowJobID, ok := jobIDCache[jobName]
					if !ok {
						var job models.ProwJob
						if err := dbc.DB.Where("name = ?", jobName).First(&job).Error; err != nil {
							if !stderrors.Is(err, gorm.ErrRecordNotFound) {
								return nil, fmt.Errorf("looking up prow job %q: %w", jobName, err)
							}
							continue
						}
						prowJobID = job.ID
						jobIDCache[jobName] = prowJobID
					}

					scale := int64(windowDays)
					rows = append(rows, models.ProwGARawTestDatum{
						Release:    rel.Release,
						WindowDays: windowDays,
						TestID:     testID,
						ProwJobID:  prowJobID,
						SuiteID:    suiteID,
						Passes:     int64(counts.success) * scale,
						Failures:   int64(counts.total-counts.success-counts.flake) * scale,
						Flakes:     int64(counts.flake) * scale,
						Runs:       int64(counts.total) * scale,
					})
				}
			}
		}
	}
	return rows, nil
}

// insertGAFixtureRows persists the synthesized rows in the loader's normal batch size.
func insertGAFixtureRows(dbc *db.DB, rows []models.ProwGARawTestDatum) error {
	if len(rows) == 0 {
		return nil
	}
	if err := dbc.DB.CreateInBatches(rows, 500).Error; err != nil {
		return fmt.Errorf("inserting GA raw test data: %w", err)
	}
	return nil
}

// markGAFixtureReleasesLoaded records every fixture release as loaded. Seed data is
// deterministic, so a fixture release without generated rows means its synthetic tests
// or jobs were not seeded, and the run must fail rather than leave a silent gap.
func markGAFixtureReleasesLoaded(dbc *db.DB, fixtureReleases []models.ReleaseDefinition, rows []models.ProwGARawTestDatum) error {
	if missing := fixtureReleasesWithoutRows(fixtureReleases, rows); len(missing) > 0 {
		return fmt.Errorf("no GA fixture rows generated for releases %v", missing)
	}

	for _, rel := range fixtureReleases {
		if rel.GADate == nil {
			return fmt.Errorf("release %s has nil GA date", rel.Release)
		}
		gaDate := *rel.GADate
		if err := dbc.DB.Exec("UPDATE release_definitions SET ga_data_loaded_date = ? WHERE release = ?", gaDate, rel.Release).Error; err != nil {
			return fmt.Errorf("recording GA seed data for %s: %w", rel.Release, err)
		}
	}
	return nil
}

// fixtureReleasesWithoutRows returns the sorted fixture release names that have no
// generated rows.
func fixtureReleasesWithoutRows(fixtureReleases []models.ReleaseDefinition, rows []models.ProwGARawTestDatum) []string {
	releasesWithRows := sets.New[string]()
	for _, row := range rows {
		releasesWithRows.Insert(row.Release)
	}
	var missing []string
	for _, rel := range fixtureReleases {
		if !releasesWithRows.Has(rel.Release) {
			missing = append(missing, rel.Release)
		}
	}
	sort.Strings(missing)
	return missing
}

// refreshAvailableGASnapshots builds GA snapshots for the seeded releases only, then
// verifies every release and window has snapshot rows. The loader skips fixture releases
// whose loaded marker already matches their GA date, preserving the synthetic fixtures.
func refreshAvailableGASnapshots(dbc *db.DB, seedReleases []models.ReleaseDefinition) error {
	names := make([]string, 0, len(seedReleases))
	for _, rel := range seedReleases {
		names = append(names, rel.Release)
	}
	sort.Strings(names)

	loader := gateststatus.New(context.Background(), dbc, false, names)
	loader.Load()
	if errs := loader.Errors(); len(errs) > 0 {
		return fmt.Errorf("refreshing available GA seed snapshots: %w", stderrors.Join(errs...))
	}

	for _, release := range names {
		for _, windowDays := range utils.GAWindows {
			var count int64
			if err := dbc.DB.Model(&models.ProwGARawTestDatum{}).
				Where("release = ? AND window_days = ?", release, windowDays).
				Count(&count).Error; err != nil {
				return fmt.Errorf("verifying GA seed snapshot for %s: %w", release, err)
			}
			if count == 0 {
				return fmt.Errorf("release %s has no %d-day GA snapshot rows after seed refresh", release, windowDays)
			}
		}
	}
	return nil
}

// requiresGAFixture identifies seed releases without a complete, eligible raw
// GA window. Attached but empty partitions still need deterministic fixtures.
func requiresGAFixture(windowErr error, hasEligibleRows bool) (bool, error) {
	if windowErr != nil {
		if stderrors.Is(windowErr, db.ErrGARawWindowIncomplete) {
			return true, nil
		}
		return false, windowErr
	}
	return !hasEligibleRows, nil
}

// hasEligibleGARawRows mirrors the snapshot loader's eligibility filter so
// seed-data creates fixtures when attached partitions contain only excluded rows.
func hasEligibleGARawRows(dbc *db.DB, release string, start, end time.Time) (bool, error) {
	var hasRows bool
	err := dbc.DB.Raw(`SELECT EXISTS (
        SELECT 1
        FROM prow_job_run_tests t
        JOIN prow_job_runs r ON r.id = t.prow_job_run_id
            AND r.prow_job_release = t.prow_job_run_release
            AND r.timestamp = t.prow_job_run_timestamp
        WHERE t.prow_job_run_release = ?
            AND t.prow_job_run_timestamp >= ? AND t.prow_job_run_timestamp < ?
            AND t.deleted_at IS NULL AND r.deleted_at IS NULL
            AND (r.labels IS NULL OR NOT r.labels @> ARRAY['InfraFailure'])
    )`, release, start, end).Scan(&hasRows).Error
	if err != nil {
		return false, fmt.Errorf("checking eligible GA raw rows for %s: %w", release, err)
	}
	return hasRows, nil
}
