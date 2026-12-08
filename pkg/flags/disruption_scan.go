package flags

import (
	"fmt"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/pflag"

	bq "github.com/openshift/sippy/pkg/bigquery"
	"github.com/openshift/sippy/pkg/disruptionscan"
)

// DisruptionScanFlags selects the rules file whose presence enables the disruption scan. The scan
// is off without it because every uncached request runs BigQuery queries, so only authenticated
// deployments should pass it.
type DisruptionScanFlags struct {
	ConfigFile string
}

func NewDisruptionScanFlags() *DisruptionScanFlags {
	return &DisruptionScanFlags{}
}

func (f *DisruptionScanFlags) BindFlags(fs *pflag.FlagSet) {
	fs.StringVar(&f.ConfigFile, "disruption-scan-config", "",
		"Disruption scan rules file (e.g. config/disruption-scan.yaml). Setting it serves /api/disruption/scan, "+
			"which requires BigQuery. Set it only on authenticated deployments, since uncached scans query BigQuery")
}

// NewScanner returns the scanner the server should serve, or nil when no config file is given or
// BigQuery is not configured. A given config is validated even without BigQuery, so a bad file
// fails at startup rather than when BigQuery is added.
func (f *DisruptionScanFlags) NewScanner(client *bq.Client) (*disruptionscan.Scanner, error) {
	if f.ConfigFile == "" {
		return nil, nil
	}
	cfg, err := disruptionscan.LoadConfig(f.ConfigFile)
	if err != nil {
		return nil, err
	}
	if client == nil {
		log.Warn("--disruption-scan-config requires BigQuery; the disruption scan stays disabled")
		return nil, nil
	}
	scanner, err := disruptionscan.NewBigQueryScanner(client, cfg)
	if err != nil {
		return nil, fmt.Errorf("unable to create disruption scanner: %w", err)
	}
	return scanner, nil
}
