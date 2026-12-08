package disruptionscan

// Upgrade types with special handling. An upgrade into a release from its immediate predecessor is
// labelled minor within a major version (5.0 to 5.1) and major across one (4.22 to 5.0). The delta
// views treat both as one class, so a minor series is comparable with its prev-GA baseline even when
// that baseline release was itself reached by a major upgrade.
const (
	upgradeMinor string = "minor"
	upgradeMajor string = "major"
)

// admitted reports whether a row takes part in the scan. A major upgrade row counts only when it
// starts from the release's immediate predecessor; other major upgrades have no comparable series.
func admitted(row PercentileRow, previous map[string]string) bool {
	if row.Key.UpgradeType != upgradeMajor {
		return true
	}
	prev := previous[row.Release]
	return prev != "" && row.FromRelease == prev
}

// classKey returns the key a series joins its prev-GA baseline and the scope on: the series key
// with an admitted major upgrade counted as minor. The series keeps its own key in the output.
func classKey(k SeriesKey) SeriesKey {
	if k.UpgradeType == upgradeMajor {
		k.UpgradeType = upgradeMinor
	}
	return k
}
