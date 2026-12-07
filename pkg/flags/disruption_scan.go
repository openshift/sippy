package flags

import (
	"github.com/spf13/pflag"

	"github.com/openshift/sippy/pkg/disruptionscan"
)

// DisruptionScanFlags selects the rules the disruption scan evaluates.
type DisruptionScanFlags struct {
	ConfigFile string
}

func NewDisruptionScanFlags() *DisruptionScanFlags {
	return &DisruptionScanFlags{}
}

func (f *DisruptionScanFlags) BindFlags(fs *pflag.FlagSet) {
	fs.StringVar(&f.ConfigFile, "disruption-scan-config", "",
		"Optional yaml file overriding the embedded disruption scan rules (see config/README.md)")
}

// GetConfig loads the configured file, or the embedded default when none is set.
func (f *DisruptionScanFlags) GetConfig() (disruptionscan.Config, error) {
	return disruptionscan.LoadConfig(f.ConfigFile)
}
