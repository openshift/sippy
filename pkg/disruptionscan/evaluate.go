package disruptionscan

import (
	"fmt"
	"sort"
	"time"

	"cloud.google.com/go/civil"
	"k8s.io/apimachinery/pkg/util/sets"
)

// releaseSeries identifies a series within one release.
type releaseSeries struct {
	Release string
	Key     SeriesKey
}

// DeltaKey identifies one row of a delta view: a release's series at a current lookback.
type DeltaKey struct {
	Release      string
	Key          SeriesKey
	LookbackDays int
}

// rowIndex organizes input rows by the role they play in a plan.
type rowIndex struct {
	cfg  Config
	plan Plan
	// current holds tracked releases' rows by series, report date and lookback.
	current map[releaseSeries]map[civil.Date]map[int]PercentileRow
	// prevGA holds the previous GA release's baseline row by series.
	prevGA map[SeriesKey]PercentileRow
	// daysAgo holds tracked releases' baseline rows by series and report date.
	daysAgo map[releaseSeries]map[civil.Date]PercentileRow
	ranges  map[DeltaKey]RangeRow
}

func newRowIndex(cfg Config, plan Plan, in Input) *rowIndex {
	ix := &rowIndex{
		cfg:     cfg,
		plan:    plan,
		current: map[releaseSeries]map[civil.Date]map[int]PercentileRow{},
		prevGA:  map[SeriesKey]PercentileRow{},
		daysAgo: map[releaseSeries]map[civil.Date]PercentileRow{},
		ranges:  map[DeltaKey]RangeRow{},
	}
	tracked := sets.New(plan.Releases...)
	lookbacks := sets.New(plan.CurrentLookbacks...)
	currentStart := plan.earliestCurrentDate(cfg)
	agoStart, agoEnd := daysAgoDate(cfg, currentStart), daysAgoDate(cfg, plan.ReportDate)
	ago := cfg.Baselines.DaysAgo

	for _, row := range in.Rows {
		if !cfg.inScope(row.Key) {
			continue
		}
		rs := releaseSeries{Release: row.Release, Key: row.Key}
		if tracked.Has(row.Release) && lookbacks.Has(row.LookbackDays) && inWindow(row.ReportDate, currentStart, plan.ReportDate) {
			byDate := ix.current[rs]
			if byDate == nil {
				byDate = map[civil.Date]map[int]PercentileRow{}
				ix.current[rs] = byDate
			}
			if byDate[row.ReportDate] == nil {
				byDate[row.ReportDate] = map[int]PercentileRow{}
			}
			byDate[row.ReportDate][row.LookbackDays] = preferred(byDate[row.ReportDate], row.LookbackDays, row)
		}
		if plan.PrevGA != nil && row.Release == plan.PrevGA.Release && row.ReportDate == plan.PrevGA.GADate &&
			row.LookbackDays == cfg.Baselines.PrevGA.LookbackDays {
			ix.prevGA[row.Key] = preferred(ix.prevGA, row.Key, row)
		}
		if tracked.Has(row.Release) && row.LookbackDays == ago.LookbackDays && row.JobRuns >= ago.MinJobRuns &&
			inWindow(row.ReportDate, agoStart, agoEnd) {
			byDate := ix.daysAgo[rs]
			if byDate == nil {
				byDate = map[civil.Date]PercentileRow{}
				ix.daysAgo[rs] = byDate
			}
			byDate[row.ReportDate] = preferred(byDate, row.ReportDate, row)
		}
	}
	for _, r := range in.Ranges {
		ix.ranges[DeltaKey{Release: r.Release, Key: r.Key, LookbackDays: r.LookbackDays}] = r
	}
	return ix
}

func inWindow(d, start, end civil.Date) bool {
	return !d.Before(start) && !d.After(end)
}

// preferred keeps the row with more job runs when the source holds duplicates for one key, so the
// choice does not depend on row order.
func preferred[K comparable](m map[K]PercentileRow, k K, row PercentileRow) PercentileRow {
	if existing, ok := m[k]; ok && existing.JobRuns >= row.JobRuns {
		return existing
	}
	return row
}

// delta compares a series' current row on date d at a lookback with the chosen baseline.
func (ix *rowIndex) delta(rs releaseSeries, d civil.Date, kind BaselineKind, lookback int) (Delta, PercentileRow, bool) {
	cur, ok := ix.current[rs][d][lookback]
	if !ok {
		return Delta{}, PercentileRow{}, false
	}
	var base PercentileRow
	switch kind {
	case BaselinePrevGA:
		base, ok = ix.prevGA[rs.Key]
	case BaselineDaysAgo:
		base, ok = ix.daysAgo[rs][daysAgoDate(ix.cfg, d)]
	default:
		ok = false
	}
	if !ok {
		return Delta{}, PercentileRow{}, false
	}
	return Delta{
		Baseline:     kind,
		LookbackDays: lookback,
		JobRuns:      cur.JobRuns,
		Current:      cur.Values,
		Compare: BaselineRow{
			Release:      base.Release,
			ReportDate:   base.ReportDate,
			LookbackDays: base.LookbackDays,
			JobRuns:      base.JobRuns,
			Values:       base.Values,
		},
		Delta: cur.Values.minus(base.Values),
	}, cur, true
}

// ruleOutcome is the result of evaluating one rule for one series.
type ruleOutcome struct {
	assessable bool
	matched    bool
	match      RuleMatch
	row        PercentileRow
}

// evaluateRule checks a rule on the report date and on each earlier report date its hold requires.
// Every held report must pass the relevance floor and the threshold, as the alert would.
func (ix *rowIndex) evaluateRule(rs releaseSeries, r Rule) ruleOutcome {
	threshold := r.threshold(rs.Key.Platform)
	var out ruleOutcome
	for i := 0; i < r.HoldReports; i++ {
		d, cur, ok := ix.delta(rs, ix.plan.ReportDate.AddDays(-i), r.Baseline, r.LookbackDays)
		if !ok {
			return out
		}
		passesFloor := cur.Relevance >= ix.cfg.Filters.MinRelevance
		if i == 0 {
			out.assessable = passesFloor
			out.row = cur
			out.match = RuleMatch{
				Rule:             r.Name,
				Baseline:         r.Baseline,
				LookbackDays:     r.LookbackDays,
				Percentile:       r.Percentile,
				ThresholdSeconds: threshold,
				DeltaSeconds:     d.Delta.get(r.Percentile),
				HoldReports:      r.HoldReports,
				Placeholder:      r.Placeholder,
			}
		}
		if !passesFloor || d.Delta.get(r.Percentile) < threshold {
			return out
		}
	}
	out.matched = true
	return out
}

// severity is how far past its threshold a match is, so matches on different percentiles compare.
func severity(m RuleMatch) float64 {
	if m.ThresholdSeconds <= 0 {
		return m.DeltaSeconds
	}
	return m.DeltaSeconds / m.ThresholdSeconds
}

// Deltas returns every delta for one baseline on the plan's report date, keyed like the rows of
// the corresponding V5 delta view. The parity test compares these with the views.
func Deltas(cfg Config, plan Plan, in Input, kind BaselineKind) map[DeltaKey]Delta {
	ix := newRowIndex(cfg, plan, in)
	out := map[DeltaKey]Delta{}
	for rs, byDate := range ix.current {
		for lookback := range byDate[plan.ReportDate] {
			if d, _, ok := ix.delta(rs, plan.ReportDate, kind, lookback); ok {
				out[DeltaKey{Release: rs.Release, Key: rs.Key, LookbackDays: lookback}] = d
			}
		}
	}
	return out
}

// Evaluate applies the configured rules to the input for a plan. It has no side effects, which is
// what makes as_of replay safe.
func Evaluate(cfg Config, plan Plan, in Input, now time.Time) Scan {
	scan := Scan{
		Replay:      plan.Replay,
		GeneratedAt: now.UTC(),
		Config:      cfg,
		Releases:    []Release{},
		Series:      []Series{},
	}
	if len(plan.Releases) == 0 {
		scan.Status = StatusNoTrackedReleases
		return scan
	}
	hasDate := !plan.ReportDate.IsZero()
	if hasDate {
		rd := plan.ReportDate
		scan.ReportDate = &rd
		agoDate := daysAgoDate(cfg, rd)
		scan.Baselines = Baselines{PrevGA: plan.PrevGA, DaysAgoReportDate: &agoDate}
	}

	ix := newRowIndex(cfg, plan, in)
	byRelease := map[string][]releaseSeries{}
	for rs := range ix.current {
		byRelease[rs.Release] = append(byRelease[rs.Release], rs)
	}

	for _, release := range plan.Releases {
		rel := Release{Release: release}
		var previous int
		for _, rs := range byRelease[release] {
			if len(ix.current[rs][plan.ReportDate]) > 0 {
				rel.Coverage.Scanned++
				if s, assessable, ok := ix.evaluateSeries(rs); ok {
					scan.Series = append(scan.Series, s)
					rel.Coverage.Qualifying++
					rel.Coverage.Assessable++
				} else if assessable {
					rel.Coverage.Assessable++
				}
			}
			if len(ix.current[rs][plan.ReportDate.AddDays(-1)]) > 0 {
				previous++
			}
		}
		rel.Freshness = ix.freshness(release, rel.Coverage.Scanned, previous, now)
		rel.Status = releaseStatus(rel)
		scan.Releases = append(scan.Releases, rel)
	}

	rankSeries(scan.Series)
	scan.Status = scanStatus(scan.Releases)
	return scan
}

// evaluateSeries returns the qualifying series record, whether the series could be assessed, and
// whether any rule matched.
func (ix *rowIndex) evaluateSeries(rs releaseSeries) (Series, bool, bool) {
	if ix.cfg.excludesBackend(rs.Key.BackendName) {
		return Series{}, false, false
	}
	assessable := false
	var matches []RuleMatch
	var top PercentileRow
	topSeverity := 0.0
	for _, r := range ix.cfg.Rules {
		out := ix.evaluateRule(rs, r)
		assessable = assessable || out.assessable
		if !out.matched {
			continue
		}
		if sev := severity(out.match); len(matches) == 0 || sev > topSeverity {
			topSeverity, top = sev, out.row
		}
		matches = append(matches, out.match)
	}
	if len(matches) == 0 {
		return Series{}, assessable, false
	}
	return Series{
		Release:    rs.Release,
		SeriesKey:  rs.Key,
		ReportDate: ix.plan.ReportDate,
		Relevance:  top.Relevance,
		JobRuns:    top.JobRuns,
		Severity:   topSeverity,
		Matches:    matches,
		Deltas:     ix.seriesDeltas(rs),
		Ranges:     ix.rangeChecks(rs, matches),
	}, true, true
}

// seriesDeltas lists the series' deltas for every baseline and lookback a rule uses.
func (ix *rowIndex) seriesDeltas(rs releaseSeries) []Delta {
	type pair struct {
		kind     BaselineKind
		lookback int
	}
	seen := sets.New[pair]()
	deltas := []Delta{}
	for _, r := range ix.cfg.Rules {
		p := pair{r.Baseline, r.LookbackDays}
		if seen.Has(p) {
			continue
		}
		seen.Insert(p)
		if d, _, ok := ix.delta(rs, ix.plan.ReportDate, r.Baseline, r.LookbackDays); ok {
			deltas = append(deltas, d)
		}
	}
	return deltas
}

// rangeChecks reports, for each matched lookback and percentile, whether the current value lies
// within the series' own range over the history window.
func (ix *rowIndex) rangeChecks(rs releaseSeries, matches []RuleMatch) []RangeCheck {
	type pair struct {
		lookback   int
		percentile Percentile
	}
	seen := sets.New[pair]()
	checks := []RangeCheck{}
	for _, m := range matches {
		p := pair{m.LookbackDays, m.Percentile}
		if seen.Has(p) {
			continue
		}
		seen.Insert(p)
		cur := ix.current[rs][ix.plan.ReportDate][m.LookbackDays]
		check := RangeCheck{LookbackDays: m.LookbackDays, Percentile: m.Percentile, Current: cur.Values.get(m.Percentile)}
		if r, ok := ix.ranges[DeltaKey{Release: rs.Release, Key: rs.Key, LookbackDays: m.LookbackDays}]; ok && r.Reports > 0 {
			lo, hi := r.Min.get(m.Percentile), r.Max.get(m.Percentile)
			within := check.Current >= lo && check.Current <= hi
			check.Min, check.Max, check.Reports, check.Within = &lo, &hi, r.Reports, &within
		}
		checks = append(checks, check)
	}
	return checks
}

// freshness decides whether a release's data supports a conclusion on the report date.
func (ix *rowIndex) freshness(release string, onReport, onPrevious int, now time.Time) Freshness {
	f := Freshness{SeriesOnReport: onReport, SeriesOnPrevious: onPrevious, PrevGABaseline: len(ix.prevGA) > 0}
	if latest, ok := ix.plan.LatestReportDates[release]; ok {
		f.LatestReportDate = &latest
	}
	if !ix.plan.ReportDate.IsZero() {
		agoDate := daysAgoDate(ix.cfg, ix.plan.ReportDate)
		for rs, byDate := range ix.daysAgo {
			if _, ok := byDate[agoDate]; rs.Release == release && ok {
				f.DaysAgoBaselines++
			}
		}
	}

	missing, stale, incomplete := false, false, false
	switch {
	case ix.plan.ReportDate.IsZero():
		missing = true
		f.Reasons = append(f.Reasons, "no report dates found for any tracked release")
	case onReport == 0 && f.LatestReportDate != nil && f.LatestReportDate.Before(ix.plan.ReportDate) && !ix.plan.Replay:
		stale = true
		f.Reasons = append(f.Reasons, fmt.Sprintf("latest report date %s precedes the scan report date %s", f.LatestReportDate, ix.plan.ReportDate))
	case onReport == 0:
		missing = true
		f.Reasons = append(f.Reasons, fmt.Sprintf("no in-scope rows on report date %s", ix.plan.ReportDate))
	}
	if !ix.plan.Replay && !ix.plan.ReportDate.IsZero() {
		if age := civil.DateOf(now.UTC()).DaysSince(ix.plan.ReportDate); age > ix.cfg.Freshness.MaxReportAgeDays {
			stale = true
			f.Reasons = append(f.Reasons, fmt.Sprintf("report date %s is %d days old", ix.plan.ReportDate, age))
		}
	}
	if onReport > 0 {
		if onPrevious > 0 && float64(onReport) < ix.cfg.Freshness.MinSeriesRatio*float64(onPrevious) {
			incomplete = true
			f.Reasons = append(f.Reasons, fmt.Sprintf("%d series on the report date versus %d on the previous report date", onReport, onPrevious))
		}
		if ix.usesBaseline(BaselinePrevGA) && !f.PrevGABaseline {
			incomplete = true
			f.Reasons = append(f.Reasons, "no previous GA baseline rows")
		}
		if ix.usesBaseline(BaselineDaysAgo) && f.DaysAgoBaselines == 0 {
			incomplete = true
			f.Reasons = append(f.Reasons, fmt.Sprintf("no %d-days-ago baseline rows", ix.cfg.Baselines.DaysAgo.DaysAgo))
		}
	}

	switch {
	case missing:
		f.State = FreshnessMissing
	case stale:
		f.State = FreshnessStale
	case incomplete:
		f.State = FreshnessIncomplete
	default:
		f.State = FreshnessFresh
	}
	return f
}

func (ix *rowIndex) usesBaseline(kind BaselineKind) bool {
	for _, r := range ix.cfg.Rules {
		if r.Baseline == kind {
			return true
		}
	}
	return false
}

func releaseStatus(r Release) Status {
	if r.Coverage.Qualifying > 0 {
		return StatusQualifying
	}
	return freshnessStatus(r.Freshness.State)
}

func freshnessStatus(state FreshnessState) Status {
	switch state {
	case FreshnessMissing:
		return StatusMissing
	case FreshnessStale:
		return StatusStale
	case FreshnessIncomplete:
		return StatusIncomplete
	default:
		return StatusNoQualifyingChange
	}
}

// scanStatus reports qualifying changes if any release has them. Otherwise it reports no change
// only when every release is fresh, and the worst freshness problem when not.
func scanStatus(releases []Release) Status {
	if len(releases) == 0 {
		return StatusNoTrackedReleases
	}
	worst := FreshnessFresh
	rank := map[FreshnessState]int{FreshnessFresh: 0, FreshnessIncomplete: 1, FreshnessStale: 2, FreshnessMissing: 3}
	for _, r := range releases {
		if r.Coverage.Qualifying > 0 {
			return StatusQualifying
		}
		if rank[r.Freshness.State] > rank[worst] {
			worst = r.Freshness.State
		}
	}
	return freshnessStatus(worst)
}

// rankSeries orders series by severity and assigns 1-based ranks. Ties fall back to the largest
// delta and then to identity so the order is stable across runs.
func rankSeries(series []Series) {
	maxDelta := func(s Series) float64 {
		m := 0.0
		for i, match := range s.Matches {
			if i == 0 || match.DeltaSeconds > m {
				m = match.DeltaSeconds
			}
		}
		return m
	}
	sort.SliceStable(series, func(i, j int) bool {
		a, b := series[i], series[j]
		if a.Severity != b.Severity {
			return a.Severity > b.Severity
		}
		if da, db := maxDelta(a), maxDelta(b); da != db {
			return da > db
		}
		return fmt.Sprint(a.Release, a.SeriesKey) < fmt.Sprint(b.Release, b.SeriesKey)
	})
	for i := range series {
		series[i].Rank = i + 1
	}
}
