package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"cloud.google.com/go/civil"
	"gorm.io/gorm"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/sippy/pkg/disruptionepisodes"
	"github.com/openshift/sippy/pkg/disruptionscan"
)

// seedDisruptionEpisodes builds recent open, filed, and recovered history without querying BigQuery.
func seedDisruptionEpisodes(database *gorm.DB, today civil.Date) error {
	return database.Transaction(func(tx *gorm.DB) error {
		ctx := context.Background()
		store := disruptionepisodes.NewStore(tx)
		const actor = "seed-data"
		const recoveryReports = 3
		for offset := -1 - recoveryReports; offset < 0; offset++ {
			date := today.AddDays(offset)
			report := seedDisruptionReport(date, today.AddDays(-58), offset == -1-recoveryReports)
			applied, err := store.ApplyReport(ctx, report, disruptionscan.EpisodeConfig{RecoveryReports: recoveryReports}, actor)
			if err != nil {
				return err
			}
			if !applied {
				return fmt.Errorf("disruption report %s was already processed", date)
			}
		}
		filed, err := store.List(ctx, disruptionepisodes.Filters{Release: "4.22", Backend: "ingress-to-oauth-server-new-connections", State: disruptionepisodes.Open, Limit: 1})
		if err != nil {
			return err
		}
		if len(filed) != 1 {
			return fmt.Errorf("missing OAuth disruption episode to investigate")
		}
		input := disruptionepisodes.InvestigationInput{
			Verdict: "regression", Summary: "The OAuth p95 increase is isolated to Azure minor upgrades and persists across daily reports.",
			RequestID: "seed-oauth-azure-01", JiraLink: "EXAMPLE-101",
			Payload: json.RawMessage(`{"suspected_phase":"control plane rollout","comparison":"previous GA","next_step":"inspect OAuth pod readiness during upgrades"}`),
		}
		if _, err := store.RecordInvestigation(ctx, filed[0].ID, input, actor); err != nil {
			return err
		}
		state := disruptionepisodes.Filed
		_, err = store.Update(ctx, filed[0].ID, disruptionepisodes.UpdateInput{State: &state}, actor)
		return err
	})
}

// seedDisruptionReport models two sustained regressions and one console spike followed by quiet reports.
func seedDisruptionReport(date, previousGA civil.Date, consoleQualifies bool) disruptionscan.EpisodeReport {
	freshness := disruptionscan.Freshness{
		State: disruptionscan.FreshnessFresh, LatestReportDate: &date, SeriesOnReport: 3,
		SeriesOnPrevious: 3, PrevGABaseline: true,
	}
	report := disruptionscan.EpisodeReport{
		Scan: disruptionscan.Scan{
			Provenance: disruptionscan.Provenance{ReportDate: &date, GeneratedAt: date.In(time.UTC).Add(7 * time.Hour)},
			Status:     disruptionscan.StatusQualifying,
			Releases:   []disruptionscan.Release{{Release: "4.22", Status: disruptionscan.StatusQualifying, Freshness: freshness}},
		},
		Quiet: sets.New[disruptionscan.EpisodeKey](),
	}
	for index, sample := range []struct {
		backend, platform string
		jobRuns           int
		p95Increase       float64
	}{
		{"kube-api-new-connections", "aws", 34, 18},
		{"ingress-to-oauth-server-new-connections", "azure", 21, 9},
		{"ingress-to-console-new-connections", "gcp", 16, 6},
	} {
		key := disruptionscan.SeriesKey{
			BackendName: sample.backend, Platform: sample.platform, Architecture: "amd64", Topology: "ha",
			Network: "ovn", IPMode: "ipv4", UpgradeType: "minor", MasterNodesUpdated: "Y", FeatureSet: "default",
		}
		const release = "4.22"
		if sample.platform == "gcp" && !consoleQualifies {
			report.Quiet.Insert(disruptionscan.EpisodeKey{Release: release, SeriesKey: key})
			continue
		}
		current := disruptionscan.Percentiles{P50: 4, P75: 7, P95: 12 + sample.p95Increase}
		report.Scan.Series = append(report.Scan.Series, disruptionscan.Series{
			Release: release, SeriesKey: key, ReportDate: date, Rank: index + 1,
			Relevance: 3, JobRuns: sample.jobRuns, Severity: sample.p95Increase / 5,
			Matches: []disruptionscan.RuleMatch{{
				Rule: "prev-ga-3d-p95", Baseline: disruptionscan.BaselinePrevGA, LookbackDays: 3,
				Percentile: disruptionscan.P95, ThresholdSeconds: 5, DeltaSeconds: sample.p95Increase, HoldReports: 3,
			}},
			Deltas: []disruptionscan.Delta{{
				Baseline: disruptionscan.BaselinePrevGA, LookbackDays: 3, JobRuns: sample.jobRuns, Current: current,
				Compare: disruptionscan.BaselineRow{Release: "4.21", ReportDate: previousGA, LookbackDays: 30,
					JobRuns: 96, Values: disruptionscan.Percentiles{P50: 4, P75: 7, P95: 12}},
				Delta: disruptionscan.Percentiles{P95: sample.p95Increase},
			}},
		})
	}
	report.Scan.Releases[0].Coverage = disruptionscan.Coverage{Scanned: 3, Assessable: 3, Qualifying: len(report.Scan.Series)}
	return report
}
