package disruptionepisodes

import (
	"testing"

	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/require"
)

// TestReprocessRejectsInvalidInputs ensures replay reports input errors before loading reports or opening a transaction.
func TestReprocessRejectsInvalidInputs(testContext *testing.T) {
	for _, test := range []struct {
		name  string
		from  civil.Date
		actor string
		want  string
	}{
		{"year zero", civil.Date{Year: 0, Month: 1, Day: 1}, "operator", "valid start date with a positive year, got 0000-01-01"},
		{"invalid date", civil.Date{Year: 2026, Month: 2, Day: 30}, "operator", "valid start date with a positive year, got 2026-02-30"},
		{"missing actor", civil.Date{Year: 2026, Month: 12, Day: 19}, "", "from 2026-12-19 requires an operator identity"},
	} {
		testContext.Run(test.name, func(subtest *testing.T) {
			store := Store{}
			require.ErrorContains(subtest, store.Reprocess(subtest.Context(), nil, test.from, test.actor), test.want)
		})
	}
}

// TestValidateReprocessDates verifies that the replay limit counts both ends of the range.
func TestValidateReprocessDates(t *testing.T) {
	latest := civil.Date{Year: 2026, Month: 12, Day: 15}
	for _, test := range []struct {
		name         string
		from, latest civil.Date
		want         string
	}{
		{name: "no reports", from: latest, want: "no available report"},
		{name: "after latest", from: latest.AddDays(1), latest: latest, want: "no available report"},
		{name: "one report", from: latest, latest: latest},
		{name: "31 days inclusive", from: civil.Date{Year: 2026, Month: 11, Day: 15}, latest: latest},
		{name: "32 days inclusive", from: civil.Date{Year: 2026, Month: 11, Day: 14}, latest: latest,
			want: "replay is limited to 31 report days; start on or after 2026-11-15"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateReprocessDates(test.from, test.latest)
			if test.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.want)
			}
		})
	}
}
