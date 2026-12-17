package main

import (
	"fmt"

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
	command := &cobra.Command{
		Use:   "disruption-episodes",
		Short: "Reconcile disruption episodes through the latest BigQuery report",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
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
			if _, err := disruptionepisodes.NewStore(database.DB).Run(ctx, scanner, false, nil, "disruption-episodes"); err != nil {
				return fmt.Errorf("reconcile disruption episodes: %w", err)
			}
			return nil
		},
	}
	postgres.BindFlags(command.Flags())
	bigQuery.BindFlags(command.Flags())
	google.BindFlags(command.Flags())
	scan.BindFlags(command.Flags())
	return command
}
