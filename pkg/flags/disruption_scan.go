package flags

import (
	"fmt"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/pflag"

	bq "github.com/openshift/sippy/pkg/bigquery"
	"github.com/openshift/sippy/pkg/disruptionscan"
)

// DisruptionScanFlags enables the disruption scan and selects the rules it evaluates. The scan is
// off by default because every uncached request runs BigQuery queries, so only authenticated
// deployments should serve it.
type DisruptionScanFlags struct {
	Enabled    bool
	ConfigFile string
}

func NewDisruptionScanFlags() *DisruptionScanFlags {
	return &DisruptionScanFlags{}
}

func (f *DisruptionScanFlags) BindFlags(fs *pflag.FlagSet) {
	fs.BoolVar(&f.Enabled, "enable-disruption-scan", false,
		"Serve /api/disruption/scan (requires BigQuery). Enable only on authenticated deployments, since uncached scans query BigQuery")
	fs.StringVar(&f.ConfigFile, "disruption-scan-config", "",
		"Optional yaml file overriding the embedded disruption scan rules (see pkg/disruptionscan/config.go)")
}

// NewScanner returns the scanner the server should serve, or nil when the scan is disabled or
// BigQuery is not configured. An enabled scan validates its config even without BigQuery, so a
// bad file fails at startup rather than when BigQuery is added.
func (f *DisruptionScanFlags) NewScanner(client *bq.Client) (*disruptionscan.Scanner, error) {
	if !f.Enabled {
		return nil, nil
	}
	cfg, err := disruptionscan.LoadConfig(f.ConfigFile)
	if err != nil {
		return nil, err
	}
	if client == nil {
		log.Warn("--enable-disruption-scan requires BigQuery; the disruption scan stays disabled")
		return nil, nil
	}
	scanner, err := disruptionscan.NewBigQueryScanner(client, cfg)
	if err != nil {
		return nil, fmt.Errorf("unable to create disruption scanner: %w", err)
	}
	return scanner, nil
}
