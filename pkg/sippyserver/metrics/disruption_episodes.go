package metrics

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/openshift/sippy/pkg/db"
	"github.com/openshift/sippy/pkg/disruptionepisodes"
)

// episodeLabels are the stable identity dimensions plus current episode state.
var episodeLabels = []string{"release", "backend_name", "platform", "architecture", "topology", "network",
	"ip_mode", "upgrade_type", "master_nodes_updated", "feature_set", "state"}

// episodeGauges keep both metrics on the same refresh path so closed and changed labels disappear.
type episodeGauges struct {
	active *prometheus.GaugeVec
	delta  *prometheus.GaugeVec
}

// newEpisodeGauges uses a caller-provided registry so metrics behavior can be tested in isolation.
func newEpisodeGauges(reg prometheus.Registerer) episodeGauges {
	factory := promauto.With(reg)
	return episodeGauges{
		active: factory.NewGaugeVec(prometheus.GaugeOpts{
			Name: "sippy_disruption_episode", Help: "Current non-closed disruption episode (1).",
		}, episodeLabels),
		delta: factory.NewGaugeVec(prometheus.GaugeOpts{
			Name: "sippy_disruption_episode_delta", Help: "Largest delta in seconds among the episode's latest matched rules.",
		}, episodeLabels),
	}
}

// disruptionEpisodeGauges are refreshed from PostgreSQL, including on public replicas.
var disruptionEpisodeGauges = newEpisodeGauges(prometheus.DefaultRegisterer)

// replace clears obsolete labels and publishes the current non-closed episodes.
func (gauges episodeGauges) replace(episodes []disruptionepisodes.Episode) {
	gauges.active.Reset()
	gauges.delta.Reset()
	for _, episode := range episodes {
		labels := []string{episode.Release, episode.BackendName, episode.Platform, episode.Architecture,
			episode.Topology, episode.Network, episode.IPMode, episode.UpgradeType, episode.MasterNodesUpdated,
			episode.FeatureSet, string(episode.State)}
		delta := 0.0
		for _, match := range episode.Latest.Data.Matches {
			delta = max(delta, match.DeltaSeconds)
		}
		gauges.active.WithLabelValues(labels...).Set(1)
		gauges.delta.WithLabelValues(labels...).Set(delta)
	}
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
