package disruptionscan

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAdmitted(t *testing.T) {
	previous := map[string]string{"5.0": "4.22", "5.1": "5.0"}
	row := func(release, upgradeType, from string) PercentileRow {
		k := awsKey
		k.UpgradeType = upgradeType
		return PercentileRow{Release: release, FromRelease: from, Key: k}
	}
	tests := []struct {
		name string
		row  PercentileRow
		want bool
	}{
		{"major upgrade from the predecessor", row("5.0", "major", "4.22"), true},
		{"major upgrade from an older release", row("5.0", "major", "4.21"), false},
		{"major upgrade into a release without a predecessor", row("6.0", "major", "5.4"), false},
		{"major upgrade without a from release into a release without a predecessor", row("6.0", "major", ""), false},
		{"minor upgrade from any release", row("5.2", "minor", "5.0"), true},
		{"micro upgrade", row("5.1", "micro", "5.1"), true},
		{"no upgrade", row("5.1", "none", ""), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, admitted(tt.row, previous))
		})
	}
}

func TestClassKey(t *testing.T) {
	with := func(upgradeType string) SeriesKey {
		k := awsKey
		k.UpgradeType = upgradeType
		return k
	}
	tests := []struct {
		name, upgradeType, want string
	}{
		{"major counts as minor", "major", "minor"},
		{"minor is unchanged", "minor", "minor"},
		{"micro is unchanged", "micro", "micro"},
		{"none is unchanged", "none", "none"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, with(tt.want), classKey(with(tt.upgradeType)))
		})
	}
}
