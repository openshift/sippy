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
