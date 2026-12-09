package disruptionscan

import (
	"testing"

	"cloud.google.com/go/bigquery"
	"github.com/stretchr/testify/assert"
)

func nullString(s string) bigquery.NullString {
	return bigquery.NullString{StringVal: s, Valid: true}
}

func nullFloat(f float64) bigquery.NullFloat64 {
	return bigquery.NullFloat64{Float64: f, Valid: true}
}

func TestSeriesRowKey(t *testing.T) {
	tests := []struct {
		name string
		row  seriesRow
		want SeriesKey
	}{
		{
			name: "all columns set",
			row: seriesRow{
				BackendName: "kube-api-new-connections", Platform: nullString("aws"), Architecture: nullString("amd64"),
				Topology: nullString("ha"), Network: nullString("ovn"), IPMode: nullString("ipv4"),
				UpgradeType: nullString("minor"), MasterNodesUpdated: nullString("Y"), FeatureSet: nullString("default"),
			},
			want: SeriesKey{
				BackendName: "kube-api-new-connections", Platform: "aws", Architecture: "amd64", Topology: "ha",
				Network: "ovn", IPMode: "ipv4", UpgradeType: "minor", MasterNodesUpdated: "Y", FeatureSet: "default",
			},
		},
		{
			name: "NULL columns become empty strings",
			row:  seriesRow{BackendName: "ingress", Platform: nullString("gcp")},
			want: SeriesKey{BackendName: "ingress", Platform: "gcp"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.row.key())
		})
	}
}

func TestToPercentileRows(t *testing.T) {
	complete := percentileBQRow{
		seriesRow:    seriesRow{Release: "5.0", BackendName: "ingress", Platform: nullString("aws")},
		FromRelease:  nullString("4.22"),
		ReportDate:   date("2026-12-01"),
		LookbackDays: 3,
		JobRuns:      40,
		Relevance:    5,
		P50:          nullFloat(1),
		P75:          nullFloat(2),
		P95:          nullFloat(3),
	}
	withNull := func(set func(*percentileBQRow)) percentileBQRow {
		r := complete
		set(&r)
		return r
	}

	rows, skipped := toPercentileRows([]percentileBQRow{
		complete,
		withNull(func(r *percentileBQRow) { r.P50 = bigquery.NullFloat64{} }),
		withNull(func(r *percentileBQRow) { r.P75 = bigquery.NullFloat64{} }),
		withNull(func(r *percentileBQRow) { r.P95 = bigquery.NullFloat64{} }),
	})
	assert.Equal(t, 3, skipped, "a NULL at any percentile drops the row")
	assert.Equal(t, []PercentileRow{{
		Release:      "5.0",
		FromRelease:  "4.22",
		Key:          SeriesKey{BackendName: "ingress", Platform: "aws"},
		ReportDate:   date("2026-12-01"),
		LookbackDays: 3,
		JobRuns:      40,
		Relevance:    5,
		Values:       Percentiles{P50: 1, P75: 2, P95: 3},
	}}, rows)

	rows, skipped = toPercentileRows(nil)
	assert.Empty(t, rows)
	assert.Zero(t, skipped)
}

func TestPredecessorPairs(t *testing.T) {
	tests := []struct {
		name string
		plan Plan
		want []predecessorPair
	}{
		{
			name: "only planned releases with a predecessor, in plan order",
			plan: Plan{
				Releases:         []string{"5.1", "5.0", "6.0"},
				PreviousReleases: map[string]string{"5.0": "4.22", "5.1": "5.0", "4.22": "4.21"},
			},
			want: []predecessorPair{{Release: "5.1", FromRelease: "5.0"}, {Release: "5.0", FromRelease: "4.22"}},
		},
		{
			name: "no predecessors gives an empty, non-nil array parameter",
			plan: Plan{Releases: []string{"5.0"}},
			want: []predecessorPair{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, predecessorPairs(tt.plan))
		})
	}
}

func TestToInt64s(t *testing.T) {
	assert.Equal(t, []int64{}, toInt64s(nil))
	assert.Equal(t, []int64{3, 7, 14}, toInt64s([]int{3, 7, 14}))
}
