package query

import (
	"strings"
	"testing"
)

// TestTestReportBQCountColumnsCoalesceNulls guards the BigQuery-backed
// /api/tests/v2 report against NULL scan failures. When a filter matches no
// tests, the overall summary aggregates an empty candidate set and BigQuery
// returns one row whose SUM(...) columns are NULL. Those columns are scanned
// into non-nullable TestBQ int fields, which fails with errors like
// "bigquery: NULL cannot be assigned to field CurrentRuns of type int".
// Executing the SQL needs a live BigQuery, so assert the query text that
// prevents the NULLs.
func TestTestReportBQCountColumnsCoalesceNulls(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want []string
	}{
		{
			name: "aggregate",
			sql:  QueryTestSummer,
			want: []string{
				"COALESCE(sum(current_runs), 0) AS current_runs",
				"COALESCE(sum(current_successes), 0) AS current_successes",
				"COALESCE(sum(current_failures), 0) AS current_failures",
				"COALESCE(sum(current_flakes), 0) AS current_flakes",
				"COALESCE(sum(previous_runs), 0) AS previous_runs",
				"COALESCE(sum(previous_successes), 0) AS previous_successes",
				"COALESCE(sum(previous_failures), 0) AS previous_failures",
				"COALESCE(sum(previous_flakes), 0) AS previous_flakes",
				"COALESCE((array_agg(open_bugs))[0], 0) AS open_bugs",
			},
		},
		{
			name: "fields",
			sql:  QueryTestFields,
			want: []string{
				"COALESCE(current_runs, 0) AS current_runs",
				"COALESCE(current_successes, 0) AS current_successes",
				"COALESCE(current_failures, 0) AS current_failures",
				"COALESCE(current_flakes, 0) AS current_flakes",
				"COALESCE(previous_runs, 0) AS previous_runs",
				"COALESCE(previous_successes, 0) AS previous_successes",
				"COALESCE(previous_failures, 0) AS previous_failures",
				"COALESCE(previous_flakes, 0) AS previous_flakes",
				"COALESCE(open_bugs, 0) AS open_bugs",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			normalized := strings.Join(strings.Fields(tt.sql), " ")
			for _, want := range tt.want {
				if !strings.Contains(normalized, want) {
					t.Errorf("missing NULL-safe expression %q", want)
				}
			}
		})
	}
}
