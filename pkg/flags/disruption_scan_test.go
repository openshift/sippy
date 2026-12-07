package flags

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDisruptionScanFlags(t *testing.T) {
	t.Run("default config when unset", func(t *testing.T) {
		f := NewDisruptionScanFlags()
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		f.BindFlags(fs)
		require.NoError(t, fs.Parse(nil))
		cfg, err := f.GetConfig()
		require.NoError(t, err)
		assert.NotEmpty(t, cfg.Rules)
	})

	t.Run("invalid file fails", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "scan.yaml")
		require.NoError(t, os.WriteFile(path, []byte("rules: []\n"), 0o600))
		f := NewDisruptionScanFlags()
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		f.BindFlags(fs)
		require.NoError(t, fs.Parse([]string{"--disruption-scan-config", path}))
		_, err := f.GetConfig()
		assert.Error(t, err)
	})
}
