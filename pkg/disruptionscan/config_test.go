package disruptionscan

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultConfigCarriesAlertRules(t *testing.T) {
	cfg, err := DefaultConfig()
	require.NoError(t, err)

	assert.Equal(t, 2, cfg.Filters.MinRelevance)
	assert.Equal(t, 30, cfg.Baselines.PrevGA.LookbackDays)
	assert.Equal(t, DaysAgoBaselineConfig{DaysAgo: 14, LookbackDays: 14, MinJobRuns: 10}, cfg.Baselines.DaysAgo)
	assert.Equal(t, 90, cfg.History.RangeDays)

	byName := map[string]Rule{}
	for _, r := range cfg.Rules {
		byName[r.Name] = r
	}
	// The 3-day prev-GA rules are the floor set by the DisruptionRegression* alerts.
	for _, want := range []struct {
		name      string
		pc        Percentile
		threshold float64
		azure     float64
		hold      int
	}{
		{"prev-ga-3d-p50", P50, 1, 2, 1},
		{"prev-ga-3d-p75", P75, 3, 3, 2},
		{"prev-ga-3d-p95", P95, 5, 5, 3},
		{"prev-ga-7d-p50", P50, 1, 2, 1},
		{"prev-ga-7d-p75", P75, 3, 3, 2},
		{"prev-ga-7d-p95", P95, 5, 5, 3},
	} {
		r, ok := byName[want.name]
		require.True(t, ok, want.name)
		assert.Equal(t, BaselinePrevGA, r.Baseline, want.name)
		assert.Equal(t, want.pc, r.Percentile, want.name)
		assert.Equal(t, want.threshold, r.threshold("aws"), want.name)
		assert.Equal(t, want.azure, r.threshold("azure"), want.name)
		assert.Equal(t, want.hold, r.HoldReports, want.name)
		assert.False(t, r.Placeholder, want.name)
	}
	for _, r := range cfg.Rules {
		if r.Baseline == BaselineDaysAgo {
			assert.True(t, r.Placeholder, "days-ago rule %s should be marked placeholder", r.Name)
		}
	}
	assert.Equal(t, []int{3, 7}, cfg.currentLookbacks())
	assert.Equal(t, 3, cfg.maxHold())
}

func TestExcludesBackend(t *testing.T) {
	cfg, err := DefaultConfig()
	require.NoError(t, err)
	tests := []struct {
		backend string
		want    bool
	}{
		{"ingress-to-oauth-server-new-connections", false},
		{"host-to-pod-network-liveness-new-connections", true},
		{"kube-api-localhost-reused-connections", true},
		{"localhost-reused-connections", false}, // patterns match the whole name, so a prefix is not enough
	}
	for _, tt := range tests {
		t.Run(tt.backend, func(t *testing.T) {
			assert.Equal(t, tt.want, cfg.excludesBackend(tt.backend))
		})
	}
}

func TestInScope(t *testing.T) {
	cfg := Config{Scope: ScopeConfig{Platforms: []string{"aws", "gcp"}, UpgradeTypes: []string{"none"}}}
	tests := []struct {
		name string
		key  SeriesKey
		want bool
	}{
		{"listed values", SeriesKey{Platform: "aws", UpgradeType: "none", Network: "ovn"}, true},
		{"unlisted platform", SeriesKey{Platform: "metal", UpgradeType: "none"}, false},
		{"unlisted upgrade type", SeriesKey{Platform: "gcp", UpgradeType: "micro"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, cfg.inScope(tt.key))
		})
	}
	assert.True(t, Config{}.inScope(SeriesKey{Platform: "anything"}), "empty scope must not filter")
}

func TestParseConfigRejectsInvalid(t *testing.T) {
	valid := string(defaultConfigYAML)
	tests := []struct {
		name    string
		mutate  func(string) string
		wantErr string
	}{
		{"unknown key", func(s string) string { return s + "\nbogus: 1\n" }, "field bogus not found"},
		{"table injection", func(s string) string {
			return strings.Replace(s, "openshift-ci-data-analysis.ci_data.", "x`; DROP TABLE y; --.a.", 1)
		}, "source.table"},
		{"bad baseline", func(s string) string { return strings.Replace(s, "baseline: prev_ga", "baseline: yesterday", 1) }, "baseline must be"},
		{"bad percentile", func(s string) string { return strings.Replace(s, "percentile: P50", "percentile: P99", 1) }, "percentile must be"},
		{"duplicate name", func(s string) string { return strings.Replace(s, "prev-ga-3d-p75", "prev-ga-3d-p50", 1) }, "duplicate rule name"},
		{"zero hold", func(s string) string { return strings.Replace(s, "hold_reports: 1", "hold_reports: 0", 1) }, "hold_reports"},
		{"bad regex", func(s string) string { return strings.Replace(s, `".*-localhost-.*"`, `"(unclosed"`, 1) }, "exclude_backends"},
		{"ratio above one", func(s string) string { return strings.Replace(s, "min_series_ratio: 0.8", "min_series_ratio: 1.5", 1) }, "min_series_ratio"},
		{"NaN ratio", func(s string) string { return strings.Replace(s, "min_series_ratio: 0.8", "min_series_ratio: .nan", 1) }, "min_series_ratio"},
		{"NaN threshold", func(s string) string { return strings.Replace(s, "threshold_seconds: 3", "threshold_seconds: .nan", 1) }, "threshold_seconds must be finite"},
		{"infinite threshold", func(s string) string { return strings.Replace(s, "threshold_seconds: 1", "threshold_seconds: .inf", 1) }, "threshold_seconds must be finite"},
		{"infinite platform threshold", func(s string) string { return strings.Replace(s, "azure: 2", "azure: -.inf", 1) }, "platform_thresholds.azure must be finite"},
		{"second document", func(s string) string { return s + "\n---\nbogus: 1\n" }, "single YAML document"},
		{"malformed second document", func(s string) string { return s + "\n---\n[unclosed\n" }, "unable to parse"},
		{"no rules", func(s string) string {
			head, _, _ := strings.Cut(s, "\nrules:")
			return head + "\nrules: []\n"
		}, "at least one rule"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tt.mutate(valid)))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestLoadConfig(t *testing.T) {
	cfg, err := LoadConfig("")
	require.NoError(t, err)
	assert.NotEmpty(t, cfg.Rules)

	path := filepath.Join(t.TempDir(), "scan.yaml")
	custom := strings.Replace(string(defaultConfigYAML), "min_relevance: 2", "min_relevance: 5", 1)
	require.NoError(t, os.WriteFile(path, []byte(custom), 0o600))
	cfg, err = LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, 5, cfg.Filters.MinRelevance)
	assert.True(t, cfg.excludesBackend("a-localhost-b"), "patterns compile when loaded from a file")

	_, err = LoadConfig(filepath.Join(t.TempDir(), "missing.yaml"))
	assert.Error(t, err)
}
