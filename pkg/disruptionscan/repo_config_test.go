package disruptionscan

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// repoConfigPath is the config file deployments pass with --disruption-scan-config, so tests
// evaluate the rules that are actually served.
var repoConfigPath = filepath.Join("..", "..", "config", "disruption-scan.yaml")

func repoConfigYAML(t testing.TB) string {
	t.Helper()
	data, err := os.ReadFile(repoConfigPath)
	require.NoError(t, err)
	return string(data)
}

func repoConfig(t testing.TB) Config {
	t.Helper()
	cfg, err := LoadConfig(repoConfigPath)
	require.NoError(t, err)
	return cfg
}
