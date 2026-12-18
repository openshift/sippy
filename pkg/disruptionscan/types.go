package disruptionscan

import (
	"math"
	"time"

	"cloud.google.com/go/civil"
)

// SeriesKey identifies a disruption series within a release. These are the columns the V5 delta
// views join on, so a prev-GA baseline matches on the key alone while the release differs.
type SeriesKey struct {
	BackendName        string `json:"backend_name"`
	Platform           string `json:"platform"`
	Architecture       string `json:"architecture"`
	Topology           string `json:"topology"`
	Network            string `json:"network"`
	IPMode             string `json:"ip_mode"`
	UpgradeType        string `json:"upgrade_type"`
	MasterNodesUpdated string `json:"master_nodes_updated"`
	FeatureSet         string `json:"feature_set"`
}

// Percentiles holds disruption seconds at each percentile the rules evaluate.
type Percentiles struct {
	P50 float64 `json:"p50"`
	P75 float64 `json:"p75"`
	P95 float64 `json:"p95"`
}

func (p Percentiles) get(pc Percentile) float64 {
	switch pc {
	case P75:
		return p.P75
	case P95:
		return p.P95
	default:
		return p.P50
	}
}

func (p Percentiles) minus(o Percentiles) Percentiles {
	return Percentiles{P50: p.P50 - o.P50, P75: p.P75 - o.P75, P95: p.P95 - o.P95}
}

// finite reports whether every percentile is a real number, since a NaN or infinite value cannot be
// compared against a threshold and cannot be encoded as JSON.
func (p Percentiles) finite() bool {
	return isFinite(p.P50) && isFinite(p.P75) && isFinite(p.P95)
}

// isFinite reports whether a value can be compared against a threshold and encoded as JSON.
func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// PercentileRow is one row of the daily percentiles table.
type PercentileRow struct {
	Release string
	// FromRelease is the release an upgrade series starts from. It is not part of the key, so a key
	// can have one row per starting release; it decides whether a major upgrade row is admitted.
	FromRelease  string
	Key          SeriesKey
	ReportDate   civil.Date
	LookbackDays int
	JobRuns      int
	Relevance    int
	Values       Percentiles
}

// RangeRow summarizes a series' values over the range window, before the report date.
type RangeRow struct {
	Release      string
	Key          SeriesKey
	LookbackDays int
	Min          Percentiles
	Max          Percentiles
	Reports      int
}

// Input is everything the evaluator reads; the BigQuery loader produces it.
type Input struct {
	Rows   []PercentileRow
	Ranges []RangeRow
}

// PrevGABaseline is the release whose GA-date row every prev-GA comparison uses.
type PrevGABaseline struct {
	Release string     `json:"release"`
	GADate  civil.Date `json:"ga_date"`
}

// Plan fixes what a scan evaluates: the report date, the releases, and the baselines.
type Plan struct {
	ReportDate civil.Date
	// Replay is true when the caller chose the report date with as_of.
	Replay bool
	// Releases are the tracked releases the scan evaluates on the report date.
	Releases []string
	// Skipped are tracked releases that are not in development with data on the report date.
	Skipped []SkippedRelease
	// CurrentLookbacks are the current-side lookbacks loaded; the rules' lookbacks unless a caller needs more.
	CurrentLookbacks []int
	// ReportDates holds each release's latest report date on or before ReportDate, and its first
	// report date, which tells a missing days-ago baseline that cannot exist yet apart from one that
	// failed to load.
	ReportDates ReportDates
	// PrevGAs are the previous GA baselines the plan's current report dates compare against.
	PrevGAs PrevGABaselines
	// PreviousReleases maps each release to its immediate predecessor, which decides the upgrade
	// class of its major upgrade rows.
	PreviousReleases map[string]string
}

// PrevGABaselines groups the previous GA baseline in effect on the report date with the ones held
// reports still compare against.
type PrevGABaselines struct {
	// Current is the previous GA baseline in effect on the report date.
	Current *PrevGABaseline
	// Held are the baselines in effect on earlier current report dates, before Current's release
	// went GA. It is empty unless a release went GA inside the hold window, and keeps a held report
	// compared against the baseline the alert saw that day.
	Held []PrevGABaseline
}

// all returns every previous GA baseline the plan's current report dates use.
func (b PrevGABaselines) all() []PrevGABaseline {
	if b.Current == nil {
		return nil
	}
	return append([]PrevGABaseline{*b.Current}, b.Held...)
}

// on returns the previous GA baseline in effect on report date d: the loaded baseline with the
// latest GA date on or before d, matching selectPrevGA.
func (b PrevGABaselines) on(d civil.Date) *PrevGABaseline {
	var best *PrevGABaseline
	for _, pg := range b.all() {
		if !pg.GADate.After(d) && (best == nil || pg.GADate.After(best.GADate)) {
			best = &pg
		}
	}
	return best
}

// ReportDates holds report dates per release, as loaded before a plan is made.
type ReportDates struct {
	// Latest is each release's latest report date, on or before as_of for a replay and on or
	// before the evaluation date for a current scan.
	Latest map[string]civil.Date
	// First is each release's first report date, regardless of as_of.
	First map[string]civil.Date
}

// SkippedRelease is a tracked release the scan does not evaluate on the report date, and why.
type SkippedRelease struct {
	Release string
	Reason  string
}

// earliestCurrentDate is the first report date the evaluator needs current rows for: enough for
// the longest hold and for comparing series counts with earlier reports.
func (p Plan) earliestCurrentDate(cfg Config) civil.Date {
	return p.ReportDate.AddDays(-max(cfg.maxHold()-1, cfg.Freshness.HistoryReports, 1))
}

// holdStart is the first report date a rule's hold reaches back to. Baselines are only needed from
// here on, since earlier current rows are read only for series counts.
func (p Plan) holdStart(cfg Config) civil.Date {
	return p.ReportDate.AddDays(-(cfg.maxHold() - 1))
}

// daysAgoDate returns the baseline report date for a current report date.
func daysAgoDate(cfg Config, d civil.Date) civil.Date {
	return d.AddDays(-cfg.Baselines.DaysAgo.DaysAgo)
}

// Request selects a scan. A nil AsOf scans the latest report date.
type Request struct {
	AsOf    *civil.Date
	Release string
}

// Status summarizes a scan or a release within it. Only no_qualifying_change asserts that complete,
// fresh data showed nothing; stale, missing and incomplete mean the scan cannot say. "Complete" means
// none of the assessable series qualified, not that every series had a baseline: series with no
// baseline row are counted in Coverage.BaselineGaps, and a release is incomplete for a baseline only
// when no series joins it.
type Status string

const (
	StatusQualifying         Status = "qualifying_changes"
	StatusNoQualifyingChange Status = "no_qualifying_change"
	StatusStale              Status = "stale"
	StatusMissing            Status = "missing"
	StatusIncomplete         Status = "incomplete"
	StatusNoTrackedReleases  Status = "no_tracked_releases"
	// StatusSkipped marks a tracked release that is not scanned on the report date; see Release.SkipReason.
	StatusSkipped Status = "skipped"
	// StatusAllReleasesSkipped means every tracked release was skipped on the report date.
	StatusAllReleasesSkipped Status = "all_releases_skipped"
)

// FreshnessState describes whether a release's data supports a conclusion.
type FreshnessState string

const (
	FreshnessFresh      FreshnessState = "fresh"
	FreshnessStale      FreshnessState = "stale"
	FreshnessMissing    FreshnessState = "missing"
	FreshnessIncomplete FreshnessState = "incomplete"
)

// Scan is the result of evaluating every tracked release on one report date.
type Scan struct {
	// Provenance is embedded so its fields stay at the top level of the JSON response.
	Provenance
	Status    Status    `json:"status"`
	Baselines Baselines `json:"baselines"`
	Releases  []Release `json:"releases"`
	Series    []Series  `json:"series"`
	Config    Config    `json:"config"`
	Links     Links     `json:"links,omitempty"`
}

// Provenance records which report date a scan covers and how and when it was produced.
type Provenance struct {
	ReportDate  *civil.Date `json:"report_date"`
	Replay      bool        `json:"replay"`
	GeneratedAt time.Time   `json:"generated_at"`
	// Cached is true when the scan came from the cache; GeneratedAt then tells when it ran, and a
	// current scan's freshness ages are as of that time.
	Cached bool `json:"cached"`
}

// Links holds HATEOAS links keyed by relation.
type Links map[string]string

// Baselines records which baselines the scan compared against.
type Baselines struct {
	PrevGA *PrevGABaseline `json:"prev_ga"`
	// DaysAgoReportDate is the baseline report date for the report date itself.
	DaysAgoReportDate *civil.Date `json:"days_ago_report_date"`
}

// Release reports one tracked release's outcome, coverage and freshness.
type Release struct {
	Release string `json:"release"`
	Status  Status `json:"status"`
	// SkipReason explains a skipped release: it went GA, or it had not started reporting yet.
	SkipReason string   `json:"skip_reason,omitempty"`
	Coverage   Coverage `json:"coverage"`
	// Freshness is omitted for skipped releases, whose data is not evaluated.
	Freshness Freshness `json:"freshness,omitzero"`
}

// Coverage counts series at each stage of the scan.
type Coverage struct {
	// Scanned series are in scope with a current row on the report date.
	Scanned int `json:"scanned"`
	// Assessable series also pass the relevance and backend filters and have a baseline for at least one rule.
	Assessable int `json:"assessable"`
	Qualifying int `json:"qualifying"`
	// BaselineGaps count scanned series with no row for a baseline the rules use, so series the
	// baseline release never ran are visible even when the release is otherwise fresh.
	BaselineGaps []BaselineGap `json:"baseline_gaps"`
	// OverflowGaps count scanned series a single rule cannot assess because its percentile delta
	// overflows, while rules on other percentiles of the same comparison still can.
	OverflowGaps []OverflowGap `json:"overflow_gaps"`
	// HeldBaselineGaps count scanned series a single rule compares on the report date but cannot
	// match because a report it holds over has a current row but no baseline row, such as an older
	// previous GA that lacks the series' upgrade class around a GA transition.
	HeldBaselineGaps []HeldBaselineGap `json:"held_baseline_gaps"`
}

// BaselineGap counts scanned series of one upgrade type, outside the excluded backends, that no rule
// on a baseline can compare: the baseline row is missing, or every rule's percentile delta against
// it overflows to infinity.
type BaselineGap struct {
	Baseline    BaselineKind `json:"baseline"`
	UpgradeType string       `json:"upgrade_type"`
	Series      int          `json:"series"`
	// RelevantSeries also pass the relevance floor at one of the baseline's rule lookbacks.
	RelevantSeries int `json:"relevant_series"`
}

// OverflowGap counts scanned series, outside the excluded backends, whose delta for one rule's
// percentile overflows to infinity on the report date or a report the rule holds over. Finite
// inputs can overflow when subtracted, and such a delta can be neither compared nor encoded.
type OverflowGap struct {
	Rule   string `json:"rule"`
	Series int    `json:"series"`
}

// HeldBaselineGap counts scanned series, outside the excluded backends, that one rule compares on
// the report date and that have a current row on an earlier report the rule holds over, but no
// baseline row that report can compare with. Like the alert, the rule treats the missing delta as a
// non-match, so the gap does not change the release's freshness or status. Held reports missing the
// current row are not counted, since low-volume series routinely skip days. Series the rule cannot
// compare on the report date are not counted either; a missing baseline row there is a BaselineGap.
type HeldBaselineGap struct {
	Rule   string `json:"rule"`
	Series int    `json:"series"`
}

// Freshness explains whether a release's data is current and complete.
type Freshness struct {
	State            FreshnessState `json:"state"`
	LatestReportDate *civil.Date    `json:"latest_report_date"`
	SeriesOnReport   int            `json:"series_on_report_date"`
	SeriesOnPrevious int            `json:"series_on_previous_report_date"`
	Reasons          []string       `json:"reasons,omitempty"`
	// PrevGABaseline is true when at least one series on the report date, outside the excluded
	// backends, joins to a previous GA baseline row.
	PrevGABaseline bool `json:"prev_ga_baseline_available"`
	// DaysAgoBaselines counts series on the report date, outside the excluded backends, that join
	// to a days-ago baseline row.
	DaysAgoBaselines int `json:"days_ago_baseline_series"`
}

// Series is a qualifying series with the evidence for flagging it.
type Series struct {
	Rank    int    `json:"rank"`
	Release string `json:"release"`
	SeriesKey
	ReportDate civil.Date `json:"report_date"`
	Relevance  int        `json:"relevance"`
	JobRuns    int        `json:"job_runs"`
	// Severity is the largest delta-to-threshold ratio among matched rules; series are ranked by it.
	Severity float64      `json:"severity"`
	Matches  []RuleMatch  `json:"matched_rules"`
	Deltas   []Delta      `json:"deltas"`
	Ranges   []RangeCheck `json:"ranges"`
}

// RuleMatch records one rule a series matched.
type RuleMatch struct {
	Rule             string       `json:"rule"`
	Baseline         BaselineKind `json:"baseline"`
	LookbackDays     int          `json:"lookback_days"`
	Percentile       Percentile   `json:"percentile"`
	ThresholdSeconds float64      `json:"threshold_seconds"`
	DeltaSeconds     float64      `json:"delta_seconds"`
	HoldReports      int          `json:"hold_reports"`
	Placeholder      bool         `json:"placeholder,omitempty"`
}

// Delta compares a series' current row with one baseline row.
type Delta struct {
	Baseline     BaselineKind `json:"baseline"`
	LookbackDays int          `json:"lookback_days"`
	JobRuns      int          `json:"job_runs"`
	Current      Percentiles  `json:"current"`
	Compare      BaselineRow  `json:"compare"`
	Delta        Percentiles  `json:"delta"`
}

// BaselineRow identifies and holds the baseline side of a delta.
type BaselineRow struct {
	Release      string      `json:"release"`
	ReportDate   civil.Date  `json:"report_date"`
	LookbackDays int         `json:"lookback_days"`
	JobRuns      int         `json:"job_runs"`
	Values       Percentiles `json:"values"`
}

// RangeCheck reports whether a current value lies within the series' range over the history window.
type RangeCheck struct {
	LookbackDays int        `json:"lookback_days"`
	Percentile   Percentile `json:"percentile"`
	Current      float64    `json:"current"`
	Min          *float64   `json:"min"`
	Max          *float64   `json:"max"`
	Reports      int        `json:"reports"`
	// Within is nil when there is no history to compare with.
	Within *bool `json:"within"`
}
