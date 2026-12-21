package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDisruptionEpisodesCommandRequiresConfig(t *testing.T) {
	command := NewDisruptionEpisodesCommand()
	command.SetArgs(nil)
	require.ErrorContains(t, command.Execute(), "--disruption-scan-config is required")
}

func TestDisruptionEpisodesReprocessDate(t *testing.T) {
	for _, test := range []struct{ name, value, wantErr string }{
		{"empty", "", "--reprocess-from requires a report date"},
		{"invalid calendar date", "2026-02-30", "--reprocess-from requires a report date"},
		{"timestamp", "2026-12-19T00:00:00Z", "--reprocess-from requires a report date"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := NewDisruptionEpisodesCommand()
			command.SetArgs([]string{"--reprocess-from=" + test.value})
			require.ErrorContains(t, command.Execute(), test.wantErr)
		})
	}
}
