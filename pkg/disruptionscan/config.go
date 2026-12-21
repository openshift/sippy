package disruptionscan

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/sets"
)

// tableNamePattern restricts source.table to a project.dataset.table reference, because it is
// formatted into SQL rather than passed as a parameter.
var tableNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_]+\.[A-Za-z0-9_]+$`)

// defaultMaxRawRunAgeHours allows one day between raw disruption job runs before diagnosing stale ingestion.
const defaultMaxRawRunAgeHours int = 24

// BaselineKind names the comparison a rule evaluates against.
type BaselineKind string

const (
	// BaselinePrevGA compares against the most recently GA'd release at its GA date, reproducing
	// BackendDisruptionPercentilesDeltaCurrentVsPrevGAV5.
	BaselinePrevGA BaselineKind = "prev_ga"
	// BaselineDaysAgo compares against the same release some days earlier, reproducing
	// BackendDisruptionPercentilesDeltaCurrentVs14DaysAgoV5.
	BaselineDaysAgo BaselineKind = "days_ago"
)

// Percentile names a disruption percentile column.
type Percentile string

const (
	P50 Percentile = "P50"
	P75 Percentile = "P75"
	P95 Percentile = "P95"
)

// Config holds every tunable of the scan so rule changes need no code change. It is the schema of
// config/disruption-scan.yaml, the file given with --disruption-scan-config; the YAML keys are the
// yaml tags below. Unknown keys, additional YAML documents, non-finite numbers and negative
// thresholds are rejected, and an invalid file stops the server.
type Config struct {
	// Source is omitted from responses, since it only matters to the server.
	Source    SourceConfig    `yaml:"source" json:"-"`
	Scope     ScopeConfig     `yaml:"scope" json:"scope"`
	Filters   FilterConfig    `yaml:"filters" json:"filters"`
	Baselines BaselineConfig  `yaml:"baselines" json:"baselines"`
	History   HistoryConfig   `yaml:"history" json:"history"`
	Freshness FreshnessConfig `yaml:"freshness" json:"freshness"`
	Episodes  EpisodeConfig   `yaml:"episodes" json:"episodes"`
	// Rules are evaluated independently; a series qualifies when any rule matches.
	Rules []Rule `yaml:"rules" json:"rules"`

	excludeBackends []*regexp.Regexp
}

// EpisodeConfig controls how long a quiet series must stay quiet and how much
// a qualifying series must grow beyond its last acknowledged evidence to reopen.
type EpisodeConfig struct {
	RecoveryReports     int     `yaml:"recovery_reports" json:"recovery_reports"`
	ReopenWindowDays    int     `yaml:"reopen_window_days" json:"reopen_window_days"`
	ReopenDeltaSeconds  float64 `yaml:"reopen_delta_seconds" json:"reopen_delta_seconds"`
	ReopenSeverityDelta float64 `yaml:"reopen_severity_delta" json:"reopen_severity_delta"`
}

// SourceConfig names the BigQuery table holding daily disruption percentiles.
type SourceConfig struct {
	// Table is a project.dataset.table reference, normally
	// BackendDisruptionPercentilesByDateWithRelevanceV5.
	Table string `yaml:"table"`
}

// ScopeConfig restricts which series are scanned. config/disruption-scan.yaml copies the V5 delta
// views' WHERE lists, because the alerts read the views. An empty list leaves that dimension unrestricted.
// UpgradeTypes filter by upgrade class: a major upgrade from the release's immediate predecessor
// counts as minor, and other major upgrades are never scanned, as in the views.
type ScopeConfig struct {
	Platforms     []string `yaml:"platforms" json:"platforms"`
	Architectures []string `yaml:"architectures" json:"architectures"`
	Networks      []string `yaml:"networks" json:"networks"`
	Topologies    []string `yaml:"topologies" json:"topologies"`
	UpgradeTypes  []string `yaml:"upgrade_types" json:"upgrade_types"`
}

// FilterConfig holds the series-level floor every rule requires, matching the alert rules.
type FilterConfig struct {
	// MinRelevance is the lowest Relevance a series needs before any rule evaluates it.
	MinRelevance int `yaml:"min_relevance" json:"min_relevance"`
	// ExcludeBackends are regular expressions matched against the whole backend name.
	ExcludeBackends []string `yaml:"exclude_backends" json:"exclude_backends"`
}

// BaselineConfig describes how each baseline row is selected.
type BaselineConfig struct {
	PrevGA  PrevGABaselineConfig  `yaml:"prev_ga" json:"prev_ga"`
	DaysAgo DaysAgoBaselineConfig `yaml:"days_ago" json:"days_ago"`
}

// PrevGABaselineConfig selects the previous GA release's row on its GA date.
type PrevGABaselineConfig struct {
	LookbackDays int `yaml:"lookback_days" json:"lookback_days"`
}

// DaysAgoBaselineConfig selects the same release's row a fixed number of days before the report date.
type DaysAgoBaselineConfig struct {
	// DaysAgo is how many days before each current report date the baseline row is read.
	DaysAgo      int `yaml:"days_ago" json:"days_ago"`
	LookbackDays int `yaml:"lookback_days" json:"lookback_days"`
	// MinJobRuns is the fewest job runs a baseline row needs to be compared with.
	MinJobRuns int `yaml:"min_job_runs" json:"min_job_runs"`
}

// HistoryConfig sets how far back the range check looks.
type HistoryConfig struct {
	// RangeDays is the window, before the report date, of the "within its range" check.
	RangeDays int `yaml:"range_days" json:"range_days"`
}

// FreshnessConfig sets when data counts as stale or incomplete.
type FreshnessConfig struct {
	// MaxReportAgeDays is how many days the latest report date may trail today before a current
	// scan is stale. Report dates already lag one day, so 2 tolerates one late load.
	MaxReportAgeDays int `yaml:"max_report_age_days" json:"max_report_age_days"`
	// MaxRawRunAgeHours is how long a release can go without a raw disruption job run before
	// a stale or incomplete scan names the last loaded run as its reason.
	MaxRawRunAgeHours int `yaml:"max_raw_run_age_hours" json:"max_raw_run_age_hours"`
	// MinSeriesRatio flags a release as incomplete when its report date has fewer than this
	// fraction of the series present on the prior report date, which indicates a partial load.
	MinSeriesRatio float64 `yaml:"min_series_ratio" json:"min_series_ratio"`
	// HistoryReports is how many previous report dates the relevance check compares with. A load can
	// keep every row while job runs collapse, so the series passing the relevance floor at each rule
	// lookback are compared with their median over these reports, which a gradual recovery cannot hide.
	HistoryReports int `yaml:"history_reports" json:"history_reports"`
}

// Rule flags a series when its delta against a baseline reaches a threshold on enough consecutive reports.
type Rule struct {
	// Name must be unique across rules.
	Name     string       `yaml:"name" json:"name"`
	Baseline BaselineKind `yaml:"baseline" json:"baseline"`
	// LookbackDays selects the current-side rows, by their lookback window.
	LookbackDays int        `yaml:"lookback_days" json:"lookback_days"`
	Percentile   Percentile `yaml:"percentile" json:"percentile"`
	// ThresholdSeconds is the minimum delta that matches; PlatformThresholds overrides it per platform.
	ThresholdSeconds   float64            `yaml:"threshold_seconds" json:"threshold_seconds"`
	PlatformThresholds map[string]float64 `yaml:"platform_thresholds,omitempty" json:"platform_thresholds,omitempty"`
	// HoldReports is how many consecutive report dates, ending at the report date, must match.
	HoldReports int `yaml:"hold_reports" json:"hold_reports"`
	// Placeholder marks thresholds that have not been tuned yet.
	Placeholder bool `yaml:"placeholder,omitempty" json:"placeholder,omitempty"`
}

// threshold returns the rule threshold that applies to a platform.
func (r Rule) threshold(platform string) float64 {
	if t, ok := r.PlatformThresholds[platform]; ok {
		return t
	}
	return r.ThresholdSeconds
}

// LoadConfig reads and validates a config file.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("unable to read disruption scan config %s: %w", path, err)
	}
	cfg, err := ParseConfig(data)
	if err != nil {
		return Config{}, fmt.Errorf("invalid disruption scan config %s: %w", path, err)
	}
	return cfg, nil
}

// ParseConfig decodes and validates a YAML config, rejecting unknown keys so typos are not ignored.
func ParseConfig(data []byte) (Config, error) {
	cfg := Config{
		Freshness: FreshnessConfig{MaxRawRunAgeHours: defaultMaxRawRunAgeHours},
		Episodes:  EpisodeConfig{RecoveryReports: 3, ReopenWindowDays: 5, ReopenDeltaSeconds: 5, ReopenSeverityDelta: 1},
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("unable to parse disruption scan config: %w", err)
	}
	// A second document would otherwise be silently ignored, along with any typo or change in it.
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return Config{}, fmt.Errorf("unable to parse disruption scan config: %w", err)
		}
		return Config{}, fmt.Errorf("disruption scan config must contain a single YAML document")
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c *Config) validate() error {
	if c.Episodes.RecoveryReports < 1 || c.Episodes.ReopenWindowDays < 1 || !isFinite(c.Episodes.ReopenDeltaSeconds) || c.Episodes.ReopenDeltaSeconds < 0 ||
		!isFinite(c.Episodes.ReopenSeverityDelta) || c.Episodes.ReopenSeverityDelta < 0 {
		return fmt.Errorf("episodes requires positive recovery_reports and reopen_window_days and finite, nonnegative reopen deltas")
	}
	if !tableNamePattern.MatchString(c.Source.Table) {
		return fmt.Errorf("source.table must be a project.dataset.table reference, got %q", c.Source.Table)
	}
	if c.Filters.MinRelevance < 0 {
		return fmt.Errorf("filters.min_relevance must not be negative")
	}
	if c.Baselines.PrevGA.LookbackDays <= 0 {
		return fmt.Errorf("baselines.prev_ga.lookback_days must be positive")
	}
	if c.Baselines.DaysAgo.DaysAgo <= 0 || c.Baselines.DaysAgo.LookbackDays <= 0 {
		return fmt.Errorf("baselines.days_ago.days_ago and lookback_days must be positive")
	}
	if c.Baselines.DaysAgo.MinJobRuns < 0 {
		return fmt.Errorf("baselines.days_ago.min_job_runs must not be negative")
	}
	if c.History.RangeDays <= 0 {
		return fmt.Errorf("history.range_days must be positive")
	}
	if c.Freshness.MaxReportAgeDays < 1 {
		return fmt.Errorf("freshness.max_report_age_days must be at least 1")
	}
	if c.Freshness.MaxRawRunAgeHours < 1 {
		return fmt.Errorf("freshness.max_raw_run_age_hours must be at least 1")
	}
	// Written so NaN fails: every comparison with NaN is false.
	if !(c.Freshness.MinSeriesRatio >= 0 && c.Freshness.MinSeriesRatio <= 1) {
		return fmt.Errorf("freshness.min_series_ratio must be between 0 and 1")
	}
	if c.Freshness.HistoryReports < 1 {
		return fmt.Errorf("freshness.history_reports must be at least 1")
	}
	if len(c.Rules) == 0 {
		return fmt.Errorf("at least one rule is required")
	}
	names := sets.New[string]()
	for _, r := range c.Rules {
		if err := r.validate(); err != nil {
			return err
		}
		if names.Has(r.Name) {
			return fmt.Errorf("duplicate rule name %q", r.Name)
		}
		names.Insert(r.Name)
	}
	c.excludeBackends = make([]*regexp.Regexp, 0, len(c.Filters.ExcludeBackends))
	for _, pattern := range c.Filters.ExcludeBackends {
		re, err := regexp.Compile("^(?:" + pattern + ")$")
		if err != nil {
			return fmt.Errorf("invalid filters.exclude_backends pattern %q: %w", pattern, err)
		}
		c.excludeBackends = append(c.excludeBackends, re)
	}
	return nil
}

func (r Rule) validate() error {
	if r.Name == "" {
		return fmt.Errorf("every rule needs a name")
	}
	if r.Baseline != BaselinePrevGA && r.Baseline != BaselineDaysAgo {
		return fmt.Errorf("rule %s: baseline must be %s or %s", r.Name, BaselinePrevGA, BaselineDaysAgo)
	}
	if r.LookbackDays <= 0 {
		return fmt.Errorf("rule %s: lookback_days must be positive", r.Name)
	}
	switch r.Percentile {
	case P50, P75, P95:
	default:
		return fmt.Errorf("rule %s: percentile must be P50, P75 or P95", r.Name)
	}
	if r.HoldReports < 1 {
		return fmt.Errorf("rule %s: hold_reports must be at least 1", r.Name)
	}
	// YAML accepts .nan and .inf, which would never match and cannot be encoded in the JSON response.
	// A negative threshold would flag series whose disruption improved.
	if !isFiniteNonNegative(r.ThresholdSeconds) {
		return fmt.Errorf("rule %s: threshold_seconds must be finite and not negative", r.Name)
	}
	for platform, threshold := range r.PlatformThresholds {
		if !isFiniteNonNegative(threshold) {
			return fmt.Errorf("rule %s: platform_thresholds.%s must be finite and not negative", r.Name, platform)
		}
	}
	return nil
}

// isFiniteNonNegative rejects NaN as well, since every comparison with NaN is false.
func isFiniteNonNegative(f float64) bool {
	return f >= 0 && !math.IsInf(f, 1)
}

// excludesBackend reports whether a backend is filtered out by the exclusion patterns.
func (c Config) excludesBackend(backend string) bool {
	for _, re := range c.excludeBackends {
		if re.MatchString(backend) {
			return true
		}
	}
	return false
}

// scopeFilter holds the scope lists as sets, built once per evaluation so membership checks on
// every input row are constant time. It is built from the current Scope rather than cached on
// Config at validation, so a Config adjusted after loading still filters by its own scope.
type scopeFilter struct {
	platforms, architectures, networks, topologies, upgradeTypes sets.Set[string]
}

func (s ScopeConfig) filter() scopeFilter {
	return scopeFilter{
		platforms:     sets.New(s.Platforms...),
		architectures: sets.New(s.Architectures...),
		networks:      sets.New(s.Networks...),
		topologies:    sets.New(s.Topologies...),
		upgradeTypes:  sets.New(s.UpgradeTypes...),
	}
}

// allows reports whether a series falls inside the scope.
func (f scopeFilter) allows(k SeriesKey) bool {
	return allowed(f.platforms, k.Platform) &&
		allowed(f.architectures, k.Architecture) &&
		allowed(f.networks, k.Network) &&
		allowed(f.topologies, k.Topology) &&
		allowed(f.upgradeTypes, k.UpgradeType)
}

// allowed treats an empty set as unrestricted.
func allowed(values sets.Set[string], v string) bool {
	return values.Len() == 0 || values.Has(v)
}

// currentLookbacks returns the distinct current-side lookbacks the rules need.
func (c Config) currentLookbacks() []int {
	seen := sets.New[int]()
	for _, r := range c.Rules {
		seen.Insert(r.LookbackDays)
	}
	return sets.List(seen)
}

// maxHold returns the longest hold any rule requires.
func (c Config) maxHold() int {
	m := 1
	for _, r := range c.Rules {
		if r.HoldReports > m {
			m = r.HoldReports
		}
	}
	return m
}
