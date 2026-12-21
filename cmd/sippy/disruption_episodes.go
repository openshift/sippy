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

// disruptionEpisodesCommandName also identifies the daily reconciliation actor and BigQuery command.
const disruptionEpisodesCommandName string = "disruption-episodes"

// NewDisruptionEpisodesCommand reconciles daily reports in a one-shot CronJob process.
func NewDisruptionEpisodesCommand() *cobra.Command {
	return newDisruptionEpisodesCommandWithUserLookup(user.Current)
}

// newDisruptionEpisodesCommandWithUserLookup resolves the OS account with currentUser for manual replays.
func newDisruptionEpisodesCommandWithUserLookup(currentUser func() (*user.User, error)) *cobra.Command {
	postgres := flags.NewPostgresDatabaseFlags()
	bigQuery := flags.NewBigQueryFlags()
	google := flags.NewGoogleCloudFlags()
	scan := flags.NewDisruptionScanFlags()
	var reprocessFrom string
	command := &cobra.Command{
		Use:   disruptionEpisodesCommandName,
		Short: "Reconcile disruption episodes through the latest BigQuery report",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			var from civil.Date
			reprocess := command.Flags().Changed("reprocess-from")
			if reprocess {
				var err error
				from, err = civil.ParseDate(reprocessFrom)
				if err != nil {
					return fmt.Errorf("--reprocess-from requires a report date in YYYY-MM-DD format: %w", err)
				}
				if from.Year < 1 {
					return fmt.Errorf("--reprocess-from requires a report date with a positive year, got %s", from)
				}
			}
			if scan.ConfigFile == "" {
				return fmt.Errorf("--disruption-scan-config is required")
			}
			actor := disruptionEpisodesCommandName
			if reprocess {
				operator, err := currentUser()
				if err != nil {
					return fmt.Errorf("identify disruption reprocessing operator: %w", err)
				}
				if operator == nil || operator.Username == "" {
					return fmt.Errorf("disruption reprocessing requires a non-empty OS username")
				}
				actor = operator.Username
			}
			ctx := command.Context()
			client, err := bigQuery.GetBigQueryClient(ctx, bqlabel.OperationalContext{
				App: bqlabel.AppSippy, Command: disruptionEpisodesCommandName, Environment: bqlabel.EnvCron,
				Operator: actor,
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
			if reprocess {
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
