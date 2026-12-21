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
