package sippyserver

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift/sippy/pkg/disruptionepisodes"
)

func TestEpisodeFilters(t *testing.T) {
	for _, test := range []struct {
		name, query string
		want        disruptionepisodes.Filters
	}{
		{"defaults", "", disruptionepisodes.Filters{Limit: 100}},
		{"all filters", "release=4.22&state=open&backend=api&verdict=noise&needs_investigation=true&limit=10&offset=3",
			disruptionepisodes.Filters{Release: "4.22", State: disruptionepisodes.Open, Backend: "api", Verdict: "noise", NeedsInvestigation: true, Limit: 10, Offset: 3}},
		{"invalid page size", "limit=501", disruptionepisodes.Filters{}},
		{"invalid offset", "offset=-1", disruptionepisodes.Filters{}},
		{"invalid view", "needs_investigation=maybe", disruptionepisodes.Filters{}},
		{"invalid state", "state=unrecognized", disruptionepisodes.Filters{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			query, err := url.ParseQuery(test.query)
			require.NoError(t, err)
			filters, err := episodeFilters(query)
			if test.want.Limit == 0 {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, filters)
		})
	}
}
