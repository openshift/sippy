package disruptionscan

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoConfigCarriesAlertRules(t *testing.T) {
	cfg := repoConfig(t)

	t.Run("filters and baselines", func(t *testing.T) {
		assert.Equal(t, 2, cfg.Filters.MinRelevance)
		assert.Equal(t, 30, cfg.Baselines.PrevGA.LookbackDays)
		assert.Equal(t, DaysAgoBaselineConfig{DaysAgo: 14, LookbackDays: 14, MinJobRuns: 10}, cfg.Baselines.DaysAgo)
		assert.Equal(t, 90, cfg.History.RangeDays)
		assert.Equal(t, 14, cfg.Freshness.HistoryReports)
	})

	// The alerts read the delta views, so the scan scans exactly the views' series.
	t.Run("scope matches the delta views", func(t *testing.T) {
		assert.Equal(t, ScopeConfig{
			Platforms:     []string{"aws", "azure", "gcp", "metal", "vsphere"},
			Architectures: []string{"amd64"},
			Networks:      []string{"sdn", "ovn"},
			Topologies:    []string{"ha", "external"},
			UpgradeTypes:  []string{"minor", "micro", "none"},
		}, cfg.Scope)
	})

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
		t.Run(want.name, func(t *testing.T) {
			r, ok := byName[want.name]
			require.True(t, ok)
			assert.Equal(t, BaselinePrevGA, r.Baseline)
			assert.Equal(t, want.pc, r.Percentile)
			assert.Equal(t, want.threshold, r.threshold("aws"))
			assert.Equal(t, want.azure, r.threshold("azure"))
			assert.Equal(t, want.hold, r.HoldReports)
			assert.False(t, r.Placeholder)
		})
	}

	t.Run("days-ago rules are placeholders", func(t *testing.T) {
		for _, r := range cfg.Rules {
			if r.Baseline == BaselineDaysAgo {
				assert.True(t, r.Placeholder, r.Name)
			}
		}
	})

	t.Run("lookbacks and longest hold", func(t *testing.T) {
		assert.Equal(t, []int{3, 7}, cfg.currentLookbacks())
		assert.Equal(t, 3, cfg.maxHold())
	})
}

func TestExcludesBackend(t *testing.T) {
	cfg := repoConfig(t)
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

func TestScopeFilter(t *testing.T) {
	scope := ScopeConfig{Platforms: []string{"aws", "gcp"}, UpgradeTypes: []string{"none"}}
	tests := []struct {
		name  string
		scope ScopeConfig
		key   SeriesKey
		want  bool
	}{
		{"listed values", scope, SeriesKey{Platform: "aws", UpgradeType: "none", Network: "ovn"}, true},
		{"unlisted platform", scope, SeriesKey{Platform: "metal", UpgradeType: "none"}, false},
		{"unlisted upgrade type", scope, SeriesKey{Platform: "gcp", UpgradeType: "micro"}, false},
		{"empty scope does not filter", ScopeConfig{}, SeriesKey{Platform: "anything"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.scope.filter().allows(tt.key))
		})
	}
}

func TestParseConfigRejectsInvalid(t *testing.T) {
	valid := repoConfigYAML(t)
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
		{"negative threshold", func(s string) string { return strings.Replace(s, "threshold_seconds: 1", "threshold_seconds: -1", 1) }, "threshold_seconds must be finite and not negative"},
		{"infinite platform threshold", func(s string) string { return strings.Replace(s, "azure: 2", "azure: -.inf", 1) }, "platform_thresholds.azure must be finite"},
		{"NaN platform threshold", func(s string) string { return strings.Replace(s, "azure: 2", "azure: .nan", 1) }, "platform_thresholds.azure must be finite"},
		{"negative platform threshold", func(s string) string { return strings.Replace(s, "azure: 2", "azure: -0.5", 1) }, "platform_thresholds.azure must be finite and not negative"},
		{"negative ratio", func(s string) string { return strings.Replace(s, "min_series_ratio: 0.8", "min_series_ratio: -0.1", 1) }, "min_series_ratio"},
		{"zero history reports", func(s string) string { return strings.Replace(s, "history_reports: 14", "history_reports: 0", 1) }, "history_reports"},
		{"zero raw run age", func(s string) string {
			return strings.Replace(s, "max_raw_run_age_hours: 24", "max_raw_run_age_hours: 0", 1)
		}, "max_raw_run_age_hours"},
		{"zero recovery reports", func(s string) string { return strings.Replace(s, "recovery_reports: 3", "recovery_reports: 0", 1) }, "episodes"},
		{"zero reopen window", func(s string) string { return strings.Replace(s, "reopen_window_days: 5", "reopen_window_days: 0", 1) }, "episodes"},
		{"NaN episode threshold", func(s string) string {
			return strings.Replace(s, "reopen_delta_seconds: 5", "reopen_delta_seconds: .nan", 1)
		}, "episodes"},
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

func TestRawRunAgeDefaultsWhenOmitted(t *testing.T) {
	cfg, err := ParseConfig([]byte(strings.Replace(repoConfigYAML(t), "  max_raw_run_age_hours: 24\n", "", 1)))
	require.NoError(t, err)
	assert.Equal(t, 24, cfg.Freshness.MaxRawRunAgeHours)
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	customPath := filepath.Join(dir, "scan.yaml")
	custom := strings.Replace(repoConfigYAML(t), "min_relevance: 2", "min_relevance: 5", 1)
	require.NoError(t, os.WriteFile(customPath, []byte(custom), 0o600))

	tests := []struct {
		name             string
		path             string
		wantErr          bool
		wantMinRelevance int
	}{
		{"repo config", repoConfigPath, false, 2},
		{"custom file", customPath, false, 5},
		{"empty path", "", true, 0},
		{"missing file", filepath.Join(dir, "missing.yaml"), true, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := LoadConfig(tt.path)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.NotEmpty(t, cfg.Rules)
			assert.Equal(t, tt.wantMinRelevance, cfg.Filters.MinRelevance)
			assert.True(t, cfg.excludesBackend("a-localhost-b"), "patterns compile when loaded")
		})
	}
}
