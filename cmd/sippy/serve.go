package main

import (
	"io/fs"
	"net/http"
	"os"
	"slices"
	"time"

	"cloud.google.com/go/storage"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	resources "github.com/openshift/sippy"
	"github.com/openshift/sippy/pkg/api/componentreadiness/dataprovider"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
	"github.com/openshift/sippy/pkg/apis/cache"
	"github.com/openshift/sippy/pkg/bigquery"
	"github.com/openshift/sippy/pkg/bigquery/bqlabel"
	"github.com/openshift/sippy/pkg/dataloader/prowloader/gcs"
	"github.com/openshift/sippy/pkg/db/models"
	"github.com/openshift/sippy/pkg/flags"
	"github.com/openshift/sippy/pkg/flags/configflags"
	"github.com/openshift/sippy/pkg/sippyserver"
	"github.com/openshift/sippy/pkg/sippyserver/metrics"
	"github.com/openshift/sippy/pkg/sippyserver/workqueue"
	"github.com/openshift/sippy/pkg/sippyserver/workqueue/symptomre"
	"github.com/openshift/sippy/pkg/testidentification"
	"github.com/openshift/sippy/pkg/util"
)

type ServerFlags struct {
	BigQueryFlags           *flags.BigQueryFlags
	CacheFlags              *flags.CacheFlags
	DBFlags                 *flags.PostgresFlags
	GoogleCloudFlags        *flags.GoogleCloudFlags
	ModeFlags               *flags.ModeFlags
	ComponentReadinessFlags *flags.ComponentReadinessFlags
	ConfigFlags             *configflags.ConfigFlags
	APIFlags                *flags.APIFlags
	JiraFlags               *flags.JiraFlags
	DisruptionScanFlags     *flags.DisruptionScanFlags
	DataProvider            string
}

func NewServerFlags() *ServerFlags {
	return &ServerFlags{
		BigQueryFlags:           flags.NewBigQueryFlags(),
		CacheFlags:              flags.NewCacheFlags(),
		DBFlags:                 flags.NewPostgresDatabaseFlags(),
		GoogleCloudFlags:        flags.NewGoogleCloudFlags(),
		ModeFlags:               flags.NewModeFlags(),
		ComponentReadinessFlags: flags.NewComponentReadinessFlags(),
		ConfigFlags:             configflags.NewConfigFlags(),
		APIFlags:                flags.NewAPIFlags(),
		JiraFlags:               flags.NewJiraFlags(),
		DisruptionScanFlags:     flags.NewDisruptionScanFlags(),
	}
}

func (f *ServerFlags) BindFlags(flagSet *pflag.FlagSet) {
	f.BigQueryFlags.BindFlags(flagSet)
	f.CacheFlags.BindFlags(flagSet)
	f.DBFlags.BindFlags(flagSet)
	f.GoogleCloudFlags.BindFlags(flagSet)
	f.ModeFlags.BindFlags(flagSet)
	f.ComponentReadinessFlags.BindFlags(flagSet)
	f.ConfigFlags.BindFlags(flagSet)
	f.APIFlags.BindFlags(flagSet)
	f.JiraFlags.BindFlags(flagSet)
	f.DisruptionScanFlags.BindFlags(flagSet)
	flagSet.StringVar(&f.DataProvider, "data-provider", "default", "Data provider: default, bigquery, or postgres")
}

func (f *ServerFlags) Validate() error {
	if err := f.ComponentReadinessFlags.Validate(); err != nil {
		return err
	}
	if err := f.APIFlags.Validate(); err != nil {
		return err
	}
	if f.DataProvider == reqopts.DataSourceBigQuery {
		return f.GoogleCloudFlags.Validate()
	}
	return nil
}

// NewServeCommand serves the Sippy API and frontend using the configured data sources.
func NewServeCommand() *cobra.Command {
	f := NewServerFlags()

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the sippy server",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := f.Validate(); err != nil {
				return errors.WithMessage(err, "error validating options")
			}

			dbc, err := f.DBFlags.GetDBClient()
			if err != nil {
				return errors.WithMessage(err, "couldn't get DB client")
			}

			cacheClient, err := f.CacheFlags.GetCacheClient()
			if err != nil {
				return errors.WithMessage(err, "couldn't get cache client")
			}

			config, err := f.ConfigFlags.GetConfig()
			if err != nil {
				log.WithError(err).Warn("error reading config file")
			}

			var bigQueryClient *bigquery.Client
			var gcsClient *storage.Client
			var crDataProvider dataprovider.DataProvider
			switch f.DataProvider {
			case "default", reqopts.DataSourceBigQuery:
				if f.GoogleCloudFlags.ServiceAccountCredentialFile != "" {
					opCtx := bqlabel.OperationalContext{
						App:     bqlabel.AppSippy,
						Command: "serve",
						// outside prod, defaults to CLI as env and USER env var as operator
						Environment: bqlabel.EnvCli,
						Operator:    os.Getenv("USER"),
					}
					env := bqlabel.EnvValue(os.Getenv("SIPPY_WEB_ENV")) // set in prod
					if slices.Contains([]bqlabel.EnvValue{bqlabel.EnvWeb, bqlabel.EnvWebAuth, bqlabel.EnvWebQE}, env) {
						opCtx.Environment = env
						opCtx.Operator = string(env)
					}
					bigQueryClient, err = f.BigQueryFlags.GetBigQueryClient(cmd.Context(), opCtx, cacheClient, f.GoogleCloudFlags.ServiceAccountCredentialFile)
					if err != nil {
						return errors.WithMessage(err, "couldn't get bigquery client")
					}

					if bigQueryClient != nil && f.CacheFlags.EnablePersistentCaching {
						bigQueryClient = f.CacheFlags.DecorateBiqQueryClientWithPersistentCache(bigQueryClient)
					}
				}
			}

			crDataProvider, err = flags.NewDataProvider(f.DataProvider, bigQueryClient, dbc, cacheClient)
			if err != nil {
				return err
			}

			gcsClient, err = gcs.NewGCSClient(cmd.Context(),
				f.GoogleCloudFlags.ServiceAccountCredentialFile,
				f.GoogleCloudFlags.OAuthClientCredentialFile,
			)
			if err != nil {
				log.WithError(err).Warn("unable to create GCS client, some APIs may not work")
			}

			// Make sure the db is initialized, otherwise let the user know:
			prowJobs := []models.ProwJob{}
			res := dbc.DB.Find(&prowJobs).Limit(1)
			if res.Error != nil {
				return errors.WithMessage(err, "error querying for a ProwJob, database may need to be initialized with --init-database")
			}

			webRoot, err := fs.Sub(resources.SippyNG, "sippy-ng/build")
			if err != nil {
				log.WithError(err).Fatal("could not load frontend")
			}

			pinnedDateTime := f.DBFlags.GetPinnedTime()

			var variantManager testidentification.VariantManager
			if bigQueryClient != nil {
				variantManager = f.ModeFlags.GetVariantManager(cmd.Context(), bigQueryClient)
			}
			views, err := f.ComponentReadinessFlags.ParseViewsFile()
			if err != nil {
				log.WithError(err).Fatal("unable to load views")
			}

			disruptionScanner, err := f.DisruptionScanFlags.NewScanner(bigQueryClient)
			if err != nil {
				return errors.WithMessage(err, "unable to set up the disruption scan")
			}

			jiraClient, err := f.JiraFlags.GetJiraClient(cmd.Context())
			if err != nil {
				log.WithError(err).Warn("unable to initialize Jira client, bug filing will be disabled")
			}

			rounding := f.ComponentReadinessFlags.TimeRounding
			server := sippyserver.NewServer(
				f.ModeFlags.GetServerMode(),
				f.APIFlags.ListenAddr,
				f.ComponentReadinessFlags.CORSAllowedOrigin,
				f.ModeFlags.GetSyntheticTestManager(),
				variantManager,
				webRoot,
				&resources.Static,
				dbc,
				gcsClient,
				f.GoogleCloudFlags.StorageBucket,
				bigQueryClient,
				crDataProvider,
				pinnedDateTime,
				cacheClient,
				rounding.Factor,
				rounding.Offset,
				views,
				config,
				f.APIFlags.EnableWriteEndpoints,
				jiraClient,
				f.APIFlags.TrustedDelegators,
			)

			if disruptionScanner != nil {
				server.SetDisruptionScanner(disruptionScanner)
			}
			if f.DisruptionScanFlags.ConfigFile != "" {
				server.EnableDisruptionEpisodes()
			}

			// Wire up async symptom re-evaluation (insert-only River client).
			if pgxPool, err := workqueue.NewPgxV5Pool(cmd.Context(), f.DBFlags.DSN); err != nil {
				log.WithError(err).Fatal("unable to create pgx/v5 pool for River work queues")
			} else if riverClient, err := workqueue.NewInsertOnlyClient(pgxPool); err != nil {
				pgxPool.Close()
				log.WithError(err).Fatal("unable to create insert-only River client")
			} else {
				server.SetSymptomReEvaluation(
					symptomre.NewSubmitter(dbc.DB, riverClient),
					symptomre.NewStatusQuerier(dbc.DB),
					symptomre.NewBatchCanceller(dbc.DB, riverClient),
				)
			}

			if f.APIFlags.MetricsAddr != "" {
				// Do an immediate metrics update
				err = metrics.RefreshMetricsDB(
					cmd.Context(),
					dbc,
					bigQueryClient,
					crDataProvider,
					util.GetReportEnd(pinnedDateTime),
					cache.NewStandardCROptions(rounding.Factor, rounding.Offset),
					views.ComponentReadiness)
				if err != nil {
					log.WithError(err).Error("error refreshing metrics")
				}

				// Refresh our metrics every 5 minutes:
				ticker := time.NewTicker(5 * time.Minute)
				quit := make(chan struct{})
				go func() {
					for {
						select {
						case <-ticker.C:
							log.Info("tick")
							err := metrics.RefreshMetricsDB(
								cmd.Context(),
								dbc,
								bigQueryClient,
								crDataProvider,
								util.GetReportEnd(pinnedDateTime),
								cache.NewStandardCROptions(rounding.Factor, rounding.Offset),
								views.ComponentReadiness)
							if err != nil {
								log.WithError(err).Error("error refreshing metrics")
							}
						case <-quit:
							ticker.Stop()
							return
						}
					}
				}()

				// Serve our metrics endpoint for prometheus to scrape
				go func() {
					http.Handle("/metrics", promhttp.Handler())
					err := http.ListenAndServe(f.APIFlags.MetricsAddr, nil) // nolint
					if err != nil {
						panic(err)
					}
				}()
			}

			server.Serve()
			return nil
		},
	}

	f.BindFlags(cmd.Flags())
	return cmd
}
