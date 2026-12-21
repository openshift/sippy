package main

import (
	"fmt"
	"os/user"

	"cloud.google.com/go/civil"
	"github.com/spf13/cobra"

	"github.com/openshift/sippy/pkg/bigquery/bqlabel"
	"github.com/openshift/sippy/pkg/disruptionepisodes"
	"github.com/openshift/sippy/pkg/flags"
)

// NewDisruptionEpisodesCommand reconciles daily reports in a one-shot CronJob process.
func NewDisruptionEpisodesCommand() *cobra.Command {
	postgres := flags.NewPostgresDatabaseFlags()
	bigQuery := flags.NewBigQueryFlags()
	google := flags.NewGoogleCloudFlags()
	scan := flags.NewDisruptionScanFlags()
	var reprocessFrom string
	command := &cobra.Command{
		Use:   "disruption-episodes",
		Short: "Reconcile disruption episodes through the latest BigQuery report",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			var from civil.Date
			actor := "disruption-episodes"
			if command.Flags().Changed("reprocess-from") {
				var err error
				from, err = civil.ParseDate(reprocessFrom)
				if err != nil {
					return fmt.Errorf("--reprocess-from requires a report date in YYYY-MM-DD format: %w", err)
				}
				operator, err := user.Current()
				if err != nil {
					return fmt.Errorf("identify disruption reprocessing operator: %w", err)
				}
				actor = operator.Username
			}
			if scan.ConfigFile == "" {
				return fmt.Errorf("--disruption-scan-config is required")
			}
			ctx := command.Context()
			client, err := bigQuery.GetBigQueryClient(ctx, bqlabel.OperationalContext{
				App: bqlabel.AppSippy, Command: "disruption-episodes", Environment: bqlabel.EnvCron,
				Operator: "disruption-episodes",
			}, nil, google.ServiceAccountCredentialFile)
			if err != nil {
				return fmt.Errorf("initialize disruption BigQuery client: %w", err)
			}
			scanner, err := scan.NewScanner(client)
			if err != nil {
				return err
			}
			database, err := postgres.GetDBClient()
			if err != nil {
				return fmt.Errorf("initialize disruption PostgreSQL client: %w", err)
			}
			store := disruptionepisodes.NewStore(database.DB)
			if !from.IsZero() {
				return store.Reprocess(ctx, scanner, from, actor)
			}
			if err := store.Run(ctx, scanner, actor); err != nil {
				return fmt.Errorf("reconcile disruption episodes: %w", err)
			}
			return nil
		},
	}
	postgres.BindFlags(command.Flags())
	bigQuery.BindFlags(command.Flags())
	google.BindFlags(command.Flags())
	scan.BindFlags(command.Flags())
	command.Flags().StringVar(&reprocessFrom, "reprocess-from", "", "Reprocess from this UTC report date (YYYY-MM-DD) after verifying that the affected reports were regenerated")
	return command
}
