package flags

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	bq "github.com/openshift/sippy/pkg/bigquery"
)

func TestDisruptionScanFlagsNewScanner(t *testing.T) {
	valid := filepath.Join("..", "..", "config", "disruption-scan.yaml")
	invalid := filepath.Join(t.TempDir(), "scan.yaml")
	require.NoError(t, os.WriteFile(invalid, []byte("rules: []\n"), 0o600))
	missing := filepath.Join(t.TempDir(), "missing.yaml")

	tests := []struct {
		name        string
		args        []string
		client      *bq.Client
		wantScanner bool
		wantErr     bool
	}{
		{name: "disabled without a config file", client: &bq.Client{}},
		{name: "config file with BigQuery", args: []string{"--disruption-scan-config", valid}, client: &bq.Client{}, wantScanner: true},
		{name: "config file without BigQuery stays off", args: []string{"--disruption-scan-config", valid}},
		{name: "invalid file fails", args: []string{"--disruption-scan-config", invalid}, client: &bq.Client{}, wantErr: true},
		{name: "invalid file fails even without BigQuery", args: []string{"--disruption-scan-config", invalid}, wantErr: true},
		{name: "missing file fails", args: []string{"--disruption-scan-config", missing}, client: &bq.Client{}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := NewDisruptionScanFlags()
			fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
			f.BindFlags(fs)
			require.NoError(t, fs.Parse(tt.args))
			scanner, err := f.NewScanner(tt.client)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantScanner, scanner != nil)
		})
	}
}
