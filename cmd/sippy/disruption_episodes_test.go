package main

import (
	"errors"
	"os/user"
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
		{"year zero", "0000-01-01", "--reprocess-from requires a report date with a positive year"},
		{"valid date", "2026-12-19", "--disruption-scan-config is required"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := NewDisruptionEpisodesCommand()
			command.SetArgs([]string{"--reprocess-from=" + test.value})
			require.ErrorContains(t, command.Execute(), test.wantErr)
		})
	}
}

// TestDisruptionEpisodesReprocessRequiresOperator checks that replay fails before initializing clients.
func TestDisruptionEpisodesReprocessRequiresOperator(t *testing.T) {
	for _, test := range []struct {
		name     string
		operator *user.User
		lookup   error
		want     string
	}{
		{name: "empty username", operator: &user.User{}, want: "requires a non-empty OS username"},
		{name: "missing operator", want: "requires a non-empty OS username"},
		{name: "lookup failure", lookup: errors.New("unknown user"), want: "identify disruption reprocessing operator: unknown user"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := newDisruptionEpisodesCommandWithUserLookup(func() (*user.User, error) { return test.operator, test.lookup })
			command.SetArgs([]string{"--reprocess-from=2026-12-19", "--disruption-scan-config=unused.yaml"})
			require.ErrorContains(t, command.Execute(), test.want)
		})
	}
}
