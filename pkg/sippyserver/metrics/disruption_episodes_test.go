package metrics

import (
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	metricsmodel "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift/sippy/pkg/disruptionepisodes"
	"github.com/openshift/sippy/pkg/disruptionscan"
)

func TestDisruptionEpisodeGaugesReplaceRatherThanRetainOldLabels(t *testing.T) {
	registry := prometheus.NewRegistry()
	gauges := newEpisodeGauges(registry)
	episode := disruptionepisodes.Episode{
		EpisodeKey: disruptionscan.EpisodeKey{Release: "4.22", SeriesKey: disruptionscan.SeriesKey{BackendName: "ingress", IPMode: "dualstack"}},
		State:      disruptionepisodes.Open,
	}
	episode.Latest.Data.Matches = []disruptionscan.RuleMatch{{Rule: "short", DeltaSeconds: 5}, {Rule: "long", DeltaSeconds: 11}}
	gauges.replace([]disruptionepisodes.Episode{episode})
	collected := make(chan prometheus.Metric)
	go func() {
		defer close(collected)
		gauges.Collect(collected)
	}()
	first := <-collected
	episode.State = disruptionepisodes.FixPending
	gauges.replace([]disruptionepisodes.Episode{episode})
	previous := []prometheus.Metric{first}
	for metric := range collected {
		previous = append(previous, metric)
	}
	require.Len(t, previous, 2)
	for _, metric := range previous {
		var value metricsmodel.Metric
		require.NoError(t, metric.Write(&value))
		assert.True(t, slices.ContainsFunc(value.GetLabel(), func(label *metricsmodel.LabelPair) bool {
			return label.GetName() == "state" && label.GetValue() == "open"
		}))
	}
	families, err := registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 2)
	for _, family := range families {
		require.Len(t, family.Metric, 1)
		metric := family.Metric[0]
		labels := map[string]string{}
		for _, label := range metric.Label {
			labels[label.GetName()] = label.GetValue()
		}
		assert.Len(t, labels, len(episodeLabels))
		assert.Equal(t, "fix_pending", labels["state"])
		assert.Equal(t, "dualstack", labels["ip_mode"])
		value := 1.0
		if family.GetName() == disruptionEpisodeDeltaMetricName {
			value = 11
		}
		assert.Equal(t, value, metric.GetGauge().GetValue())
	}
	gauges.replace(nil)
	families, err = registry.Gather()
	require.NoError(t, err)
	assert.Empty(t, families)
}
