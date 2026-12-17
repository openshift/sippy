package metrics

import (
	"context"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/openshift/sippy/pkg/db"
	"github.com/openshift/sippy/pkg/disruptionepisodes"
)

// Episode metric names are stable for dashboards and alerts.
const (
	disruptionEpisodeMetricName      = "sippy_disruption_episode"
	disruptionEpisodeDeltaMetricName = "sippy_disruption_episode_delta"
)

// episodeLabels are the stable identity dimensions plus current episode state.
var episodeLabels = []string{"release", "backend_name", "platform", "architecture", "topology", "network",
	"ip_mode", "upgrade_type", "master_nodes_updated", "feature_set", "state"}

// episodeMetricSnapshot holds both metric families for one complete refresh.
type episodeMetricSnapshot []prometheus.Metric

// episodeGauges serves both metric families from the same immutable snapshot.
type episodeGauges struct {
	active   *prometheus.Desc
	delta    *prometheus.Desc
	snapshot atomic.Pointer[episodeMetricSnapshot]
}

// newEpisodeGauges uses a caller-provided registry so metrics behavior can be tested in isolation.
func newEpisodeGauges(reg prometheus.Registerer) *episodeGauges {
	gauges := &episodeGauges{
		active: prometheus.NewDesc(disruptionEpisodeMetricName, "Current non-closed disruption episode (1).", episodeLabels, nil),
		delta:  prometheus.NewDesc(disruptionEpisodeDeltaMetricName, "Largest delta in seconds among the episode's latest matched rules.", episodeLabels, nil),
	}
	reg.MustRegister(gauges)
	return gauges
}

// disruptionEpisodeGauges are refreshed from PostgreSQL, including on public replicas.
var disruptionEpisodeGauges = newEpisodeGauges(prometheus.DefaultRegisterer)

// Describe declares the two families even before the first database refresh.
func (gauges *episodeGauges) Describe(descriptors chan<- *prometheus.Desc) {
	descriptors <- gauges.active
	descriptors <- gauges.delta
}

// Collect pins a single snapshot until all metrics for this scrape have been sent.
func (gauges *episodeGauges) Collect(metrics chan<- prometheus.Metric) {
	if snapshot := gauges.snapshot.Load(); snapshot != nil {
		for _, metric := range *snapshot {
			metrics <- metric
		}
	}
}

// replace publishes the current non-closed episodes together, dropping obsolete labels.
func (gauges *episodeGauges) replace(episodes []disruptionepisodes.Episode) {
	snapshot := make(episodeMetricSnapshot, 0, 2*len(episodes))
	for _, episode := range episodes {
		labels := []string{episode.Release, episode.BackendName, episode.Platform, episode.Architecture,
			episode.Topology, episode.Network, episode.IPMode, episode.UpgradeType, episode.MasterNodesUpdated,
			episode.FeatureSet, string(episode.State)}
		delta := 0.0
		for _, match := range episode.Latest.Data.Matches {
			delta = max(delta, match.DeltaSeconds)
		}
		snapshot = append(snapshot,
			prometheus.MustNewConstMetric(gauges.active, prometheus.GaugeValue, 1, labels...),
			prometheus.MustNewConstMetric(gauges.delta, prometheus.GaugeValue, delta, labels...),
		)
	}
	gauges.snapshot.Store(&snapshot)
}

// refreshDisruptionEpisodeMetrics only reads stored episodes and never invokes the disruption scanner.
func refreshDisruptionEpisodeMetrics(ctx context.Context, dbc *db.DB) error {
	episodes, err := disruptionepisodes.NewStore(dbc.DB).Active(ctx)
	if err != nil {
		return err
	}
	disruptionEpisodeGauges.replace(episodes)
	return nil
}
