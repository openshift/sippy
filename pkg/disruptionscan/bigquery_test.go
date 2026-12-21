package disruptionscan

import (
	"math"
	"regexp"
	"strings"
	"testing"

	"cloud.google.com/go/bigquery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func nullString(s string) bigquery.NullString {
	return bigquery.NullString{StringVal: s, Valid: true}
}

func nullFloat(f float64) bigquery.NullFloat64 {
	return bigquery.NullFloat64{Float64: f, Valid: true}
}

// TestRawJobReleasePattern checks target attribution in the raw freshness fallback.
func TestRawJobReleasePattern(t *testing.T) {
	pattern := regexp.MustCompile(rawJobReleasePattern)
	tests := []struct {
		name, jobName, want string
	}{
		{"upgrade from stable to 5.2", "periodic-ci-openshift-release-main-ci-5.2-upgrade-from-stable-5.1-e2e-aws-ovn-upgrade", "5.2"},
		{"upgrade from stable to 4.23", "periodic-ci-openshift-release-main-ci-4.23-upgrade-from-stable-4.22-e2e", "4.23"},
		{"EUS upgrade with target qualifier", "periodic-ci-openshift-openshift-tests-private-release-4.16-multi-nightly-4.16-eus-upgrade-from-4.14-ibmz-hypershift-mce-replace-f28", "4.16"},
		{"upgrade from without a target", "periodic-release-main-upgrade-from-stable-5.1-e2e", ""},
		{"multi-upgrade target", "release-openshift-origin-installer-e2e-aws-upgrade-4.19-to-4.20-to-4.21-to-5.1-ci", "5.1"},
		{"adjacent release tokens", "upgrade-4.19-5.1", "5.1"},
		{"source release at start", "4.19-to-5.1-e2e", "5.1"},
		{"single release token", "periodic-release-5.1-e2e", "5.1"},
		{"leading release token", "5.1-e2e", "5.1"},
		{"embedded version is not a release token", "periodic-release-5.1-ocp5.2-e2e", "5.1"},
		{"no release token", "periodic-release-main-e2e", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			targetName, _, _ := strings.Cut(test.jobName, rawJobUpgradeFromSeparator)
			match := pattern.FindStringSubmatch(targetName)
			if test.want == "" {
				assert.Empty(t, match)
				return
			}
			require.Len(t, match, 2)
			assert.Equal(t, test.want, match[1])
		})
	}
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
		withNull(func(r *percentileBQRow) { r.P50 = nullFloat(math.NaN()) }),
		withNull(func(r *percentileBQRow) { r.P75 = nullFloat(math.Inf(1)) }),
		withNull(func(r *percentileBQRow) { r.P95 = nullFloat(math.Inf(-1)) }),
	})
	assert.Equal(t, 6, skipped, "a NULL, NaN or infinite value at any percentile drops the row")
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

func TestToRangeRows(t *testing.T) {
	finite := rangeBQRow{
		seriesRow:    seriesRow{Release: "5.0", BackendName: "ingress", Platform: nullString("aws")},
		LookbackDays: 3,
		MinP50:       1, MaxP50: 2,
		MinP75: 3, MaxP75: 4,
		MinP95: 5, MaxP95: 6,
		Reports: 20,
	}
	with := func(set func(*rangeBQRow)) rangeBQRow {
		r := finite
		set(&r)
		return r
	}

	ranges, skipped := toRangeRows([]rangeBQRow{
		finite,
		with(func(r *rangeBQRow) { r.MinP50 = math.NaN() }),
		with(func(r *rangeBQRow) { r.MaxP95 = math.Inf(1) }),
	})
	assert.Equal(t, 2, skipped, "a NaN or infinite bound drops the range")
	assert.Equal(t, []RangeRow{{
		Release:      "5.0",
		Key:          SeriesKey{BackendName: "ingress", Platform: "aws"},
		LookbackDays: 3,
		Min:          Percentiles{P50: 1, P75: 3, P95: 5},
		Max:          Percentiles{P50: 2, P75: 4, P95: 6},
		Reports:      20,
	}}, ranges)
}

func TestPercentilesFinite(t *testing.T) {
	tests := []struct {
		name string
		p    Percentiles
		want bool
	}{
		{"real numbers", Percentiles{P50: 0, P75: -1, P95: 2.5}, true},
		{"NaN", Percentiles{P50: math.NaN()}, false},
		{"positive infinity", Percentiles{P75: math.Inf(1)}, false},
		{"negative infinity", Percentiles{P95: math.Inf(-1)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.p.finite())
		})
	}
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
