package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/andygrunwald/go-jira"
	"github.com/openshift/sippy/pkg/api"
	"github.com/openshift/sippy/pkg/api/componentreadiness"
	sippyv1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
	"github.com/openshift/sippy/pkg/dataloader/regressioncacheloader"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/push"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"google.golang.org/api/option"
	"k8s.io/apimachinery/pkg/util/sets"

	bqcachedclient "github.com/openshift/sippy/pkg/bigquery"
	"github.com/openshift/sippy/pkg/dataloader/featuregateloader"
	"github.com/openshift/sippy/pkg/dataloader/variantsyncer"
	"github.com/openshift/sippy/pkg/flags/configflags"
	"github.com/openshift/sippy/pkg/sippyserver"
	"github.com/openshift/sippy/pkg/variantregistry"

	v1 "github.com/openshift/sippy/pkg/apis/config/v1"
	"github.com/openshift/sippy/pkg/dataloader"
	"github.com/openshift/sippy/pkg/dataloader/bugloader"
	"github.com/openshift/sippy/pkg/dataloader/gateststatus"
	"github.com/openshift/sippy/pkg/dataloader/jiraloader"
	"github.com/openshift/sippy/pkg/dataloader/loaderwithmetrics"
	"github.com/openshift/sippy/pkg/dataloader/prmergesyncloader"
	"github.com/openshift/sippy/pkg/dataloader/prowloader"
	"github.com/openshift/sippy/pkg/dataloader/prowloader/gcs"
	"github.com/openshift/sippy/pkg/dataloader/prowloader/github"
	releasedefloader "github.com/openshift/sippy/pkg/dataloader/releasedefloader"
	"github.com/openshift/sippy/pkg/dataloader/releaseloader"
	"github.com/openshift/sippy/pkg/dataloader/testownershiploader"
	"github.com/openshift/sippy/pkg/db"
	"github.com/openshift/sippy/pkg/flags"
	"github.com/openshift/sippy/pkg/github/commenter"
)

type LoadFlags struct {
	Loaders []string

	InitDatabase bool

	Architectures []string
	Releases      []string

	BigQueryFlags           *flags.BigQueryFlags
	ConfigFlags             *configflags.ConfigFlags
	DBFlags                 *flags.PostgresFlags
	GithubCommenterFlags    *flags.GithubCommenterFlags
	GoogleCloudFlags        *flags.GoogleCloudFlags
	ModeFlags               *flags.ModeFlags
	CacheFlags              *flags.CacheFlags
	ComponentReadinessFlags *flags.ComponentReadinessFlags
	JiraFlags               *flags.JiraFlags
	JobVariantsInputFile    string
	LogLevel                string
	ProwLoadSince           string
	SkipMatviewRefresh      bool
	ForceGARefresh          bool
	// DataProvider selects the component readiness data backend used by the
	// regression cache loader: "default" (auto-select from the configured
	// clients), "bigquery", or "postgres" (PostgreSQL-only, requires no BigQuery
	// credentials). See flags.NewDataProvider for the selection logic.
	DataProvider string
}

// want a single total load and refresh time
var loadMetricGauge = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "sippy_data_load_refresh_minutes",
	Help: "Minutes to load and refresh db",
})

func NewLoadFlags() *LoadFlags {
	return &LoadFlags{
		BigQueryFlags:           flags.NewBigQueryFlags(),
		ConfigFlags:             configflags.NewConfigFlags(),
		DBFlags:                 flags.NewPostgresDatabaseFlags(),
		GithubCommenterFlags:    flags.NewGithubCommenterFlags(),
		GoogleCloudFlags:        flags.NewGoogleCloudFlags(),
		ModeFlags:               flags.NewModeFlags(),
		CacheFlags:              flags.NewCacheFlags(),
		ComponentReadinessFlags: flags.NewComponentReadinessFlags(),
		JiraFlags:               flags.NewJiraFlags(),
	}
}

func (f *LoadFlags) BindFlags(fs *pflag.FlagSet) {
	f.BigQueryFlags.BindFlags(fs)
	f.ConfigFlags.BindFlags(fs)
	f.DBFlags.BindFlags(fs)
	f.GithubCommenterFlags.BindFlags(fs)
	f.GoogleCloudFlags.BindFlags(fs)
	f.ModeFlags.BindFlags(fs)
	f.CacheFlags.BindFlags(fs)
	f.ComponentReadinessFlags.BindFlags(fs)
	f.JiraFlags.BindFlags(fs)

	fs.BoolVar(&f.InitDatabase, "init-database", false, "Migrate the DB before loading")
	fs.StringArrayVar(&f.Loaders, "loader", []string{"release-definitions", "pr-merge-sync", "prow", "releases", "jira", "github", "bugs", "test-mapping", "feature-gates", "ga-test-status"}, "Which data sources to use for data loading")
	fs.StringArrayVar(&f.Releases, "release", f.Releases, "Which releases to load (one per arg instance)")
	fs.StringArrayVar(&f.Architectures, "arch", f.Architectures, "Which architectures to load (one per arg instance)")
	fs.StringVar(&f.JobVariantsInputFile, "job-variants-input-file", "expected-job-variants.json", "JSON input file for the job-variants loader")
	fs.StringVar(&f.LogLevel, "log-level", "info", "Log level")
	fs.StringVar(&f.ProwLoadSince, "prow-load-since", "", "Override how far back to load prow jobs (e.g. 2024-01-15T00:00:00Z or 72h for 72 hours ago)")
	fs.BoolVar(&f.SkipMatviewRefresh, "skip-matview-refresh", false, "Skip refreshing materialized views after loading")
	fs.BoolVar(&f.ForceGARefresh, "force-ga-refresh", false, "Force rebuilding GA test status snapshots from PostgreSQL raw data")
	fs.StringVar(&f.DataProvider, "data-provider", "default", "Data provider for component readiness regression cache loading: default (PostgreSQL when available, otherwise BigQuery), bigquery, or postgres (PostgreSQL-only, requires no BigQuery credentials)")
}

// loadJiraClients shares one OAuth HTTP client across a load job's Jira consumers.
type loadJiraClients struct {
	flags      *flags.JiraFlags
	ctx        context.Context
	httpClient *http.Client
	baseURL    string
}

// serviceAccountHTTPClient initializes OAuth on first use during loader construction.
func (c *loadJiraClients) serviceAccountHTTPClient() (*http.Client, string, error) {
	if c.httpClient == nil {
		client, baseURL, err := c.flags.GetServiceAccountHTTPClient(c.ctx)
		if err != nil {
			return nil, "", err
		}
		c.httpClient, c.baseURL = client, baseURL
	}
	return c.httpClient, c.baseURL, nil
}

// jiraClient supplies the regression tracker with the job's shared OAuth client or legacy PAT client.
func (c *loadJiraClients) jiraClient() (*jira.Client, error) {
	if !c.flags.ServiceAccount {
		return c.flags.GetJiraClient(c.ctx)
	}
	client, baseURL, err := c.serviceAccountHTTPClient()
	if err != nil {
		return nil, err
	}
	jiraClient, err := jira.NewClient(client, baseURL)
	if err != nil {
		return nil, fmt.Errorf("create Jira service-account client: %w", err)
	}
	return jiraClient, nil
}

// loader selects authentication for Jira data reads without changing legacy loader configuration.
func (c *loadJiraClients) loader(dbc *db.DB) (*jiraloader.JiraLoader, error) {
	if !c.flags.ServiceAccount {
		return jiraloader.New(dbc), nil
	}
	client, baseURL, err := c.serviceAccountHTTPClient()
	if err != nil {
		return nil, fmt.Errorf("configure Jira data loader: %w", err)
	}
	return jiraloader.NewWithClient(c.ctx, dbc, client, baseURL), nil
}

// NewLoadCommand refreshes configured CI data sources and regression tracking state.
// nolint:gocyclo
func NewLoadCommand() *cobra.Command {
	f := NewLoadFlags()

	cmd := &cobra.Command{
		Use:   "load",
		Short: "Load data in the database",
		RunE: func(cmd *cobra.Command, args []string) error {
			level, err := log.ParseLevel(f.LogLevel)
			if err != nil {
				log.WithError(err).Fatal("cannot parse log-level")
			}
			log.SetLevel(level)

			if err := f.ComponentReadinessFlags.Validate(); err != nil {
				return errors.WithMessage(err, "error validating options")
			}

			loaders := make([]dataloader.DataLoader, 0)
			allErrs := []error{}

			// Cancel syncing after 4 hours
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Hour*4)
			defer cancel()

			start := time.Now()

			// Get a DB client if possible. Some loaders do not need one, so this dbErr may end up non-nil,
			// each loader block should check if it needs the db connection.
			var dbErr error
			dbc, err := f.DBFlags.GetDBClient()
			if err != nil {
				dbErr = errors.WithMessage(err, "could not get db client: %+v")
			} else if f.InitDatabase {
				t := f.DBFlags.GetPinnedTime()
				if err := dbc.UpdateSchema(t); err != nil {
					dbErr = errors.WithMessage(err, "could not migrate db")
				}
			}

			// likewise get a cache client if possible, though some things operate without it.
			cacheClient, cacheErr := f.CacheFlags.GetCacheClient()
			if cacheErr != nil {
				log.WithError(cacheErr).Info("cache client not available, proceeding without caching")
				cacheClient = nil // error hygiene, since we pass this down to quite a few functions
			}

			// initializing a bigquery client different from the normal one
			opCtx, ctx := bqcachedclient.OpCtxForCronEnv(ctx, "load")
			bqc, bigqueryErr := bqcachedclient.New(
				ctx, opCtx, cacheClient,
				f.GoogleCloudFlags.ServiceAccountCredentialFile,
				f.BigQueryFlags.BigQueryProject, f.BigQueryFlags.BigQueryDataset, f.BigQueryFlags.ReleasesTable)
			if bigqueryErr == nil {
				if f.CacheFlags.EnablePersistentCaching {
					bqc = f.CacheFlags.DecorateBiqQueryClientWithPersistentCache(bqc)
				}
			}

			// Read release definitions from PG for downstream loader construction.
			// Falls back to BQ if PG is empty (e.g., first run before the
			// release-definitions loader has populated the table). Loaders that query
			// their own release data, such as ga-test-status, must not depend on
			// BigQuery availability.
			var releaseConfigs []sippyv1.Release
			if f.InitDatabase || loadersRequiringReleaseConfigs(f.Loaders) {
				releaseConfigs = []sippyv1.Release{}
				if dbErr == nil {
					releaseConfigs, err = api.GetReleasesFromDB(context.Background(), dbc)
					if err != nil {
						return errors.Wrapf(err, "error querying release definitions from postgres")
					}
				}
				if len(releaseConfigs) == 0 && bigqueryErr == nil {
					releaseConfigs, err = api.GetReleasesFromBigQuery(context.Background(), bqc)
					if err != nil {
						return errors.Wrapf(err, "error querying releases from bigquery")
					}
				}
			}

			// Ensure partitions exist for all releases (only when InitDatabase is true)
			if f.InitDatabase && dbErr == nil {
				err = ensurePartitionsForReleases(dbc, releaseConfigs)
				if err != nil {
					return errors.Wrapf(err, "error ensuring partitions")
				}

				// Clean up old partitions
				detached, dropped, err := dbc.CleanupPartitions(false)
				if err != nil {
					log.WithError(err).Warning("failed to cleanup old partitions, continuing with load")
				} else {
					log.Infof("Partition cleanup complete: detached %d, dropped %d", detached, dropped)
				}
			}

			// Sippy Config
			config, err := f.ConfigFlags.GetConfig()
			if err != nil {
				return err
			}

			var refreshMatviews bool
			var promPusher *push.Pusher
			if pushgateway := os.Getenv("SIPPY_PROMETHEUS_PUSHGATEWAY"); pushgateway != "" {
				promPusher = push.New(pushgateway, "sippy-prow-job-loader")
				promPusher.Collector(loadMetricGauge)
			}

			var regressionCacheAdded bool
			jiraClients := &loadJiraClients{flags: f.JiraFlags, ctx: ctx}
			for _, l := range f.Loaders {
				if l == "release-definitions" {
					if bigqueryErr != nil {
						return errors.Wrap(bigqueryErr, "CRITICAL error getting BigQuery client which prevents release-definitions loading")
					}
					if dbErr != nil {
						return errors.Wrap(dbErr, "CRITICAL error getting postgres client which prevents release-definitions loading")
					}
					rdl := releasedefloader.NewReleaseDefinitionLoader(ctx, dbc, bqc)
					loaders = append(loaders, rdl)
				}

				// TODO: remove "component-readiness-cache" and "regression-tracker" once the cronjob
				// manifests are updated to use "regression-cache".
				if l == "component-readiness-cache" || l == "regression-tracker" || l == "regression-cache" {
					if regressionCacheAdded {
						continue
					}
					regressionCacheAdded = true

					// A BigQuery client error is only fatal here when credentials were
					// actually provided (i.e. the supplied credentials are broken). When no
					// BigQuery credentials are configured, allow PG-only mode by passing a nil
					// BigQuery client to flags.NewDataProvider below and letting its cascade
					// select an available provider (or return a clear, provider-specific error).
					bqClient := bqc
					if bigqueryErr != nil {
						if f.GoogleCloudFlags.ServiceAccountCredentialFile != "" {
							return errors.Wrap(bigqueryErr, "CRITICAL error getting BigQuery client which prevents regression-cache loading")
						}
						bqClient = nil
					}
					if dbErr != nil {
						return errors.Wrap(dbErr, "CRITICAL error getting postgres client which prevents regression-cache loading")
					}
					if cacheErr != nil {
						return errors.Wrap(cacheErr, "couldn't get cache client")
					}
					if f.CacheFlags.RedisURL == "" {
						return fmt.Errorf("--redis-url is required")
					}

					views, err := f.ComponentReadinessFlags.ParseViewsFile()
					if err != nil {
						return errors.Wrap(err, "error parsing views file")
					}
					if len(views.ComponentReadiness) == 0 {
						return fmt.Errorf("no component readiness views provided")
					}

					jiraClient, jErr := jiraClients.jiraClient()
					if jErr != nil {
						return errors.Wrap(jErr, "CRITICAL error getting jira client which prevents regression tracking")
					}
					regressionStore := componentreadiness.NewPostgresRegressionStore(dbc, jiraClient)

					crDataProvider, err := flags.NewDataProvider(f.DataProvider, bqClient, dbc, cacheClient)
					if err != nil {
						return errors.Wrap(err, "error creating data provider for regression cache loader")
					}

					rcl, err := regressioncacheloader.New(
						dbc, crDataProvider, config, views.ComponentReadiness, releaseConfigs,
						f.ComponentReadinessFlags.TimeRounding.Factor,
						f.ComponentReadinessFlags.TimeRounding.Offset,
						regressionStore,
					)
					if err != nil {
						return errors.Wrap(err, "error creating regression cache loader")
					}
					loaders = append(loaders, rcl)
				}

				if l == "releases" {
					if dbErr != nil {
						return dbErr
					}
					loaders = append(loaders, releaseloader.New(ctx, dbc, bqc, f.Releases, f.Architectures, releaseConfigs))
				}

				if l == "pr-merge-sync" {
					if dbErr != nil {
						return dbErr
					}
					ghClient := github.New(ctx, github.OpenshiftOrg)
					loaders = append(loaders, prmergesyncloader.New(ctx, dbc, ghClient))
				}

				// Prow Loader
				if l == "prow" {
					refreshMatviews = true
					if dbErr != nil {
						return dbErr
					}
					prowLoader, err := f.prowLoader(ctx, dbc, config, releaseConfigs, promPusher)
					if err != nil {
						return err
					}

					loaders = append(loaders, prowLoader)
				}

				// JIRA Loader
				if l == "jira" {
					if dbErr != nil {
						return dbErr
					}
					jiraLoader, err := jiraClients.loader(dbc)
					if err != nil {
						return err
					}
					loaders = append(loaders, jiraLoader)
				}

				// Load mapping for jira components to tests
				if l == "test-mapping" {
					refreshMatviews = true
					if dbErr != nil {
						return dbErr
					}
					cl, err := testownershiploader.New(ctx,
						dbc,
						f.GoogleCloudFlags.ServiceAccountCredentialFile,
						f.GoogleCloudFlags.OAuthClientCredentialFile)
					if err != nil {
						return errors.WithMessage(err, "failed to create component loader")
					}

					loaders = append(loaders, cl)
				}

				// Bug Loader
				if l == "bugs" {
					if dbErr != nil {
						return dbErr
					}
					if bigqueryErr != nil {
						return errors.WithMessage(bigqueryErr, "could not get bigquery client")
					}
					loaders = append(loaders, bugloader.New(ctx, dbc, bqc))
				}

				// Load Job Variants into BigQuery
				if l == "job-variants" {
					variantsLoader, err := f.jobVariantsLoader(ctx)
					if err != nil {
						return err
					}
					loaders = append(loaders, variantsLoader)
				}

				// Sync postgres variants from BigQuery -- directly updates all jobs immediately
				// without us waiting to see the job again.
				if l == "sync-variants" {
					refreshMatviews = true
					if bigqueryErr != nil {
						return errors.WithMessage(bigqueryErr, "could not get bigquery client")
					}
					vs, err := variantsyncer.New(dbc, bqc)
					if err != nil {
						return err
					}
					loaders = append(loaders, vs)
				}

				// Feature gates
				if l == "feature-gates" {
					refreshMatviews = true
					if dbErr != nil {
						return dbErr
					}
					ghc := github.New(ctx, github.OpenshiftOrg)
					fgLoader := featuregateloader.New(ctx, dbc, ghc.APIClient(), releaseConfigs)
					loaders = append(loaders, fgLoader)
				}

				if l == "ga-test-status" {
					refreshMatviews = true
					if dbErr != nil {
						return errors.Wrap(dbErr, "CRITICAL error getting postgres client which prevents ga-test-status loading")
					}
					loaders = append(loaders, gateststatus.New(ctx, dbc, f.ForceGARefresh, f.Releases))
				}

			}

			// Run loaders with the metrics wrapper
			l := loaderwithmetrics.New(loaders)
			l.Load()
			if len(l.Errors()) > 0 {
				allErrs = append(allErrs, l.Errors()...)
			}

			elapsed := time.Since(start)
			log.WithField("elapsed", elapsed).Info("database load complete")

			if refreshMatviews && !f.SkipMatviewRefresh {
				if err := sippyserver.RefreshData(cmd.Context(), dbc, cacheClient, sippyserver.RefreshOptions{}); err != nil {
					log.WithError(err).Error("refresh failed")
					allErrs = append(allErrs, err)
				}
			}

			elapsed = time.Since(start)
			log.WithField("elapsed", elapsed).Info("load and refresh complete")

			if promPusher != nil {
				loadMetricGauge.Set(float64(elapsed.Minutes()))
				log.Info("pushing metrics to prometheus gateway")
				if err := promPusher.Add(); err != nil {
					log.WithError(err).Error("could not push to prometheus pushgateway")
				} else {
					log.Info("successfully pushed metrics to prometheus gateway")
				}
			}

			if len(allErrs) > 0 {
				log.Warningf("%d errors were encountered while loading database:", len(allErrs))
				for _, err := range allErrs {
					log.Error(err.Error())
				}
				return fmt.Errorf("errors were encountered while loading database, see logs for details")
			}
			log.Info("no errors encountered during db refresh")
			return nil
		},
	}

	f.BindFlags(cmd.Flags())

	return cmd
}

func (f *LoadFlags) jobVariantsLoader(ctx context.Context) (dataloader.DataLoader, error) {
	bigQueryClient, err := bigquery.NewClient(ctx, f.BigQueryFlags.BigQueryProject,
		option.WithCredentialsFile(f.GoogleCloudFlags.ServiceAccountCredentialFile))
	if err != nil {
		log.WithError(err).Error("CRITICAL error getting BigQuery client which prevents importing prow jobs")
		return nil, err
	}

	inputFile := f.JobVariantsInputFile

	file, err := os.Open(inputFile)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	// Read the contents of the file
	jsonData, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}

	// Unmarshal JSON data into a map
	var expectedVariants map[string]map[string]string
	err = json.Unmarshal(jsonData, &expectedVariants)
	if err != nil {
		return nil, err
	}

	log.Infof("Loaded expected job variant data from: %s", inputFile)
	opCtx, _ := bqcachedclient.OpCtxForCronEnv(ctx, "load")
	syncer := variantregistry.NewJobVariantsLoader(bigQueryClient, opCtx, f.BigQueryFlags.BigQueryProject,
		f.BigQueryFlags.BigQueryDataset, "job_variants", expectedVariants)
	return syncer, nil

}

func (f *LoadFlags) prowLoader(ctx context.Context, dbc *db.DB, sippyConfig *v1.SippyConfig, releaseConfigs []sippyv1.Release, promPusher *push.Pusher) (dataloader.DataLoader, error) {
	gcsClient, err := gcs.NewGCSClient(ctx,
		f.GoogleCloudFlags.ServiceAccountCredentialFile,
		f.GoogleCloudFlags.OAuthClientCredentialFile,
	)
	if err != nil {
		log.WithError(err).Error("CRITICAL error getting GCS client which prevents importing prow jobs")
		return nil, err
	}

	opCtx, ctx := bqcachedclient.OpCtxForCronEnv(ctx, "load")
	bigQueryClient, err := bqcachedclient.New(
		ctx, opCtx, nil,
		f.GoogleCloudFlags.ServiceAccountCredentialFile, f.BigQueryFlags.BigQueryProject, f.BigQueryFlags.BigQueryDataset, f.BigQueryFlags.ReleasesTable)
	if err != nil {
		log.WithError(err).Error("CRITICAL error getting BigQuery client which prevents importing prow jobs")
		return nil, err
	}

	var githubClient *github.Client
	for _, l := range f.Loaders {
		if l == "github" {
			githubClient = github.New(ctx, github.OpenshiftOrg)
			break
		}
	}

	ghCommenter, err := commenter.NewGitHubCommenter(githubClient, dbc, f.GithubCommenterFlags.ExcludeReposCommenting, f.GithubCommenterFlags.IncludeReposCommenting)
	if err != nil {
		log.WithError(err).Error("CRITICAL error initializing GitHub commenter which prevents importing prow jobs")
		return nil, err
	}

	releases := f.Releases
	if len(releases) == 0 { // if not specified, use those defined in the Releases table
		for _, config := range releaseConfigs {
			releases = append(releases, config.Release) // could filter by capability if needed
		}
	}

	syntheticReleaseJobOverrides, err := variantregistry.BuildSyntheticReleaseJobOverrides(sippyConfig.Releases)
	if err != nil {
		return nil, fmt.Errorf("error building synthetic release job overrides: %w", err)
	}

	var loadSince *time.Time
	if f.ProwLoadSince != "" {
		t, err := parseProwLoadSince(f.ProwLoadSince)
		if err != nil {
			return nil, fmt.Errorf("invalid --prow-load-since value %q: %w", f.ProwLoadSince, err)
		}
		loadSince = &t
	}

	return prowloader.New(
		ctx,
		dbc,
		gcsClient,
		bigQueryClient,
		githubClient,
		f.ModeFlags.GetVariantManager(ctx, bigQueryClient),
		f.ModeFlags.GetSyntheticTestManager(),
		releases,
		sippyConfig,
		ghCommenter,
		promPusher,
		loadSince,
		syntheticReleaseJobOverrides), nil
}

// parseProwLoadSince parses a time value that is either an absolute RFC3339 timestamp
// or a Go duration string (e.g. "72h") interpreted as a duration ago from now.
func parseProwLoadSince(val string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, val); err == nil {
		return t, nil
	}
	d, err := time.ParseDuration(val)
	if err != nil {
		return time.Time{}, fmt.Errorf("must be an RFC3339 timestamp (e.g. 2024-01-15T00:00:00Z) or a duration (e.g. 72h)")
	}
	return time.Now().Add(-d), nil
}

// ensurePartitionsForReleases creates partitions for all configured releases.
// It uses a 7 day lookback window plus 2 days forward from today.
// Errors are logged but ignored to prevent blocking the load process.
// loadersRequiringReleaseConfigs reports whether any selected loader consumes the
// release definitions fetched from PostgreSQL or BigQuery. Loaders absent from this
// set query the releases they need themselves.
func loadersRequiringReleaseConfigs(loaders []string) bool {
	needsReleaseConfigs := sets.New(
		"component-readiness-cache",
		"regression-tracker",
		"regression-cache",
		"releases",
		"prow",
		"feature-gates",
	)
	for _, loader := range loaders {
		if needsReleaseConfigs.Has(loader) {
			return true
		}
	}
	return false
}

func ensurePartitionsForReleases(dbc *db.DB, releaseConfigs []sippyv1.Release) error {
	// Extract release names from release configs
	releases := make([]string, 0, len(releaseConfigs))
	for _, r := range releaseConfigs {
		releases = append(releases, r.Release)
	}

	if len(releases) == 0 {
		log.Warning("No releases found, skipping partition creation")
		return nil
	}

	// Calculate date range: 7 days back, 2 days forward
	startDate := time.Now().AddDate(0, 0, -7)
	endDate := time.Now().AddDate(0, 0, 2)

	log.Infof("Ensuring partitions for %d releases from %s to %s",
		len(releases), startDate.Format("2006-01-02"), endDate.Format("2006-01-02"))

	count, err := dbc.EnsurePartitions(releases, startDate, endDate, false)
	if err != nil {
		return err
	}

	log.Infof("Successfully ensured %d partitions across all partitioned tables", count)
	return nil
}
