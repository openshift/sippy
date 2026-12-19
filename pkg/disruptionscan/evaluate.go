package disruptionscan

import (
	"cmp"
	"fmt"
	"math"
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
	// prevGA holds each previous GA baseline's row by class key, so a minor series joins the
	// baseline's major upgrade from its predecessor.
	prevGA map[PrevGABaseline]map[SeriesKey]PercentileRow
	// daysAgo holds tracked releases' baseline rows by series and report date.
	daysAgo map[releaseSeries]map[civil.Date]PercentileRow
	ranges  map[DeltaKey]RangeRow
}

func newRowIndex(cfg Config, plan Plan, in Input) *rowIndex {
	ix := &rowIndex{
		cfg:     cfg,
		plan:    plan,
		current: map[releaseSeries]map[civil.Date]map[int]PercentileRow{},
		prevGA:  map[PrevGABaseline]map[SeriesKey]PercentileRow{},
		daysAgo: map[releaseSeries]map[civil.Date]PercentileRow{},
		ranges:  map[DeltaKey]RangeRow{},
	}
	tracked := sets.New(plan.Releases...)
	lookbacks := sets.New(plan.CurrentLookbacks...)
	currentStart := plan.earliestCurrentDate(cfg)
	agoStart, agoEnd := daysAgoDate(cfg, plan.holdStart(cfg)), daysAgoDate(cfg, plan.ReportDate)
	ago := cfg.Baselines.DaysAgo
	prevGAs := sets.New(plan.PrevGAs.all()...)
	scope := cfg.Scope.filter()

	for _, row := range in.Rows {
		if !admitted(row, plan.PreviousReleases) || !scope.allows(classKey(row.Key)) {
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
			byDate[row.ReportDate][row.LookbackDays] = preferred(byDate[row.ReportDate], row.LookbackDays, row, roleCurrent)
		}
		if b := (PrevGABaseline{Release: row.Release, GADate: row.ReportDate}); prevGAs.Has(b) &&
			row.LookbackDays == cfg.Baselines.PrevGA.LookbackDays {
			byKey := ix.prevGA[b]
			if byKey == nil {
				byKey = map[SeriesKey]PercentileRow{}
				ix.prevGA[b] = byKey
			}
			ck := classKey(row.Key)
			byKey[ck] = preferred(byKey, ck, row, roleBaseline)
		}
		if tracked.Has(row.Release) && row.LookbackDays == ago.LookbackDays && row.JobRuns >= ago.MinJobRuns &&
			inWindow(row.ReportDate, agoStart, agoEnd) {
			byDate := ix.daysAgo[rs]
			if byDate == nil {
				byDate = map[civil.Date]PercentileRow{}
				ix.daysAgo[rs] = byDate
			}
			byDate[row.ReportDate] = preferred(byDate, row.ReportDate, row, roleBaseline)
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

// rowRole is the side of a delta a row is on. It decides how tied duplicates merge.
type rowRole int

const (
	// roleCurrent rows keep the larger percentiles, which make a delta larger.
	roleCurrent rowRole = iota
	// roleBaseline rows keep the smaller percentiles, which make a delta larger.
	roleBaseline
)

// preferred chooses between duplicate rows for one key. BigQuery returns rows unordered, so the
// result must depend only on the rows themselves: more job runs wins, then relevance, and rows
// tied on both are merged.
func preferred[K comparable](m map[K]PercentileRow, k K, row PercentileRow, role rowRole) PercentileRow {
	existing, ok := m[k]
	if !ok {
		return row
	}
	switch c := cmp.Or(cmp.Compare(existing.JobRuns, row.JobRuns), cmp.Compare(existing.Relevance, row.Relevance)); {
	case c > 0:
		return existing
	case c < 0:
		return row
	}
	return mergeTied(existing, row, role)
}

// mergeTied combines duplicates tied on job runs and relevance. Each percentile takes the tied
// value that makes a delta larger for the row's role, because each rule evaluates one percentile
// and picking a whole row could hide a regression at another: the row with the smaller baseline P50
// can carry the larger P95. Tied rows share a key, report date and lookback; only the starting
// release and the upgrade type a class key folds together can differ, and the merge keeps the
// smaller of those so the result does not depend on row order.
func mergeTied(a, b PercentileRow, role rowRole) PercentileRow {
	if cmp.Or(cmp.Compare(b.FromRelease, a.FromRelease), cmp.Compare(b.Key.UpgradeType, a.Key.UpgradeType)) < 0 {
		a, b = b, a
	}
	pick := func(x, y float64) float64 {
		if role == roleBaseline {
			return min(x, y)
		}
		return max(x, y)
	}
	a.Values = Percentiles{
		P50: pick(a.Values.P50, b.Values.P50),
		P75: pick(a.Values.P75, b.Values.P75),
		P95: pick(a.Values.P95, b.Values.P95),
	}
	return a
}

// comparison is a delta together with the current row it was computed from, since rule evaluation
// reads the current row's relevance and job runs alongside the delta.
type comparison struct {
	delta   Delta
	current PercentileRow
}

// seconds returns the delta at one percentile.
func (c comparison) seconds(p Percentile) float64 {
	return c.delta.Delta.get(p)
}

// compare compares a series' current row on date d at a lookback with the chosen baseline. Finite
// rows can still overflow when subtracted, so a percentile of the result may be infinite; each rule
// checks only its own percentile, and callers that encode a whole delta check them all.
func (ix *rowIndex) compare(rs releaseSeries, d civil.Date, kind BaselineKind, lookback int) (comparison, bool) {
	cur, ok := ix.current[rs][d][lookback]
	if !ok {
		return comparison{}, false
	}
	base, ok := ix.baselineRow(rs, d, kind)
	if !ok {
		return comparison{}, false
	}
	return comparison{
		delta: Delta{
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
		},
		current: cur,
	}, true
}

// baselineRow returns the baseline row a series' current row on date d compares against. Each date
// uses the baseline in effect that day, so held reports can join an older previous GA.
func (ix *rowIndex) baselineRow(rs releaseSeries, d civil.Date, kind BaselineKind) (PercentileRow, bool) {
	switch kind {
	case BaselinePrevGA:
		if b := ix.plan.PrevGAs.on(d); b != nil {
			row, ok := ix.prevGA[*b][classKey(rs.Key)]
			return row, ok
		}
	case BaselineDaysAgo:
		row, ok := ix.daysAgo[rs][daysAgoDate(ix.cfg, d)]
		return row, ok
	}
	return PercentileRow{}, false
}

// ruleComparison returns the comparison a rule reads for a series on date d. ok is false when the
// baseline row is missing or the rule's percentile delta overflows, since neither can be compared
// with a threshold.
func (ix *rowIndex) ruleComparison(rs releaseSeries, d civil.Date, r Rule) (comparison, bool) {
	c, ok := ix.compare(rs, d, r.Baseline, r.LookbackDays)
	if !ok || !isFinite(c.seconds(r.Percentile)) {
		return comparison{}, false
	}
	return c, true
}

// overflows reports whether the rule's percentile delta joins a baseline row but overflows on the
// report date or a report the rule holds over, which keeps the rule from assessing the series.
func (ix *rowIndex) overflows(rs releaseSeries, r Rule) bool {
	for i := 0; i < r.HoldReports; i++ {
		c, ok := ix.compare(rs, ix.plan.ReportDate.AddDays(-i), r.Baseline, r.LookbackDays)
		if ok && !isFinite(c.seconds(r.Percentile)) {
			return true
		}
	}
	return false
}

// missesHeldBaseline reports whether a report the rule holds over, before the report date, has the
// series' current row but no baseline row to compare it with. The alert would not fire without that
// delta either, so the rule treats it as a non-match, but it is counted so the gap is visible. A held
// report missing the current row is routine for low-volume series and is not counted. Nor is a series
// the rule cannot compare on the report date: it never reaches the held reports, and a missing
// report-date baseline row is already counted in the baseline gaps.
func (ix *rowIndex) missesHeldBaseline(rs releaseSeries, r Rule) bool {
	if _, ok := ix.compare(rs, ix.plan.ReportDate, r.Baseline, r.LookbackDays); !ok {
		return false
	}
	for i := 1; i < r.HoldReports; i++ {
		d := ix.plan.ReportDate.AddDays(-i)
		if _, ok := ix.current[rs][d][r.LookbackDays]; !ok {
			continue
		}
		if _, ok := ix.baselineRow(rs, d, r.Baseline); !ok {
			return true
		}
	}
	return false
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
		c, ok := ix.ruleComparison(rs, ix.plan.ReportDate.AddDays(-i), r)
		if !ok {
			return out
		}
		delta, cur := c.seconds(r.Percentile), c.current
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
				DeltaSeconds:     delta,
				HoldReports:      r.HoldReports,
				Placeholder:      r.Placeholder,
			}
		}
		if !passesFloor || delta < threshold {
			return out
		}
	}
	out.matched = true
	return out
}

// severity is how far past its threshold a match is, so matches on different percentiles compare.
// A finite delta over a tiny threshold can overflow; the ratio is capped at the largest finite
// value so the match still ranks first and the scan can be encoded as JSON.
func severity(m RuleMatch) float64 {
	if m.ThresholdSeconds <= 0 {
		return m.DeltaSeconds
	}
	return min(m.DeltaSeconds/m.ThresholdSeconds, math.MaxFloat64)
}

// Deltas returns every delta for one baseline on the plan's report date, keyed like the rows of
// the corresponding V5 delta view. The parity test compares these with the views. Deltas with an
// overflowing percentile are left out, as they cannot be encoded as JSON.
func Deltas(cfg Config, plan Plan, in Input, kind BaselineKind) map[DeltaKey]Delta {
	ix := newRowIndex(cfg, plan, in)
	out := map[DeltaKey]Delta{}
	for rs, byDate := range ix.current {
		for lookback := range byDate[plan.ReportDate] {
			if c, ok := ix.compare(rs, plan.ReportDate, kind, lookback); ok && c.delta.Delta.finite() {
				out[DeltaKey{Release: rs.Release, Key: rs.Key, LookbackDays: lookback}] = c.delta
			}
		}
	}
	return out
}

// Evaluate applies the configured rules to the input for a plan. It has no side effects, which is
// what makes as_of replay safe.
func Evaluate(cfg Config, plan Plan, in Input, now time.Time) Scan {
	return evaluatePlan(cfg, plan, in, now, nil)
}

// evaluatePlan optionally captures per-series recovery evidence without changing the scan response.
func evaluatePlan(cfg Config, plan Plan, in Input, now time.Time, quiet sets.Set[EpisodeKey]) Scan {
	scan := Scan{
		Provenance: Provenance{Replay: plan.Replay, GeneratedAt: now.UTC()},
		Config:     cfg,
		Releases:   []Release{},
		Series:     []Series{},
	}
	if len(plan.Releases) == 0 && len(plan.Skipped) == 0 {
		scan.Status = StatusNoTrackedReleases
		return scan
	}
	if !plan.ReportDate.IsZero() {
		rd := plan.ReportDate
		scan.ReportDate = &rd
		agoDate := daysAgoDate(cfg, rd)
		scan.Baselines = Baselines{PrevGA: plan.PrevGAs.Current, DaysAgoReportDate: &agoDate}
	}

	ix := newRowIndex(cfg, plan, in)
	byRelease := map[string][]releaseSeries{}
	for rs := range ix.current {
		byRelease[rs.Release] = append(byRelease[rs.Release], rs)
	}
	for _, release := range plan.Releases {
		rel, qualifying := ix.evaluateRelease(release, byRelease[release], now, quiet)
		scan.Releases = append(scan.Releases, rel)
		scan.Series = append(scan.Series, qualifying...)
	}
	for _, s := range plan.Skipped {
		scan.Releases = append(scan.Releases, skippedRelease(s))
	}

	rankSeries(scan.Series)
	scan.Status = scanStatus(scan.Releases)
	return scan
}

// evaluateRelease evaluates one scanned release's series and returns the release's coverage,
// freshness and status along with its qualifying series.
func (ix *rowIndex) evaluateRelease(release string, series []releaseSeries, now time.Time, quiet sets.Set[EpisodeKey]) (Release, []Series) {
	rel := Release{Release: release}
	var qualifying []Series
	for _, rs := range series {
		if len(ix.current[rs][ix.plan.ReportDate]) == 0 {
			continue
		}
		rel.Coverage.Scanned++
		out := ix.evaluateSeries(rs)
		if out.assessable {
			rel.Coverage.Assessable++
		}
		if out.qualifying {
			rel.Coverage.Qualifying++
			qualifying = append(qualifying, out.series)
		} else if quiet != nil && ix.confirmedQuiet(rs) {
			quiet.Insert(EpisodeKey{Release: rs.Release, SeriesKey: rs.Key})
		}
	}
	counts := ix.countSeries(series)
	rel.Coverage.BaselineGaps = baselineGaps(counts)
	rel.Coverage.OverflowGaps = ruleGaps(ix.cfg.Rules, counts.overflows, func(rule string, n int) OverflowGap {
		return OverflowGap{Rule: rule, Series: n}
	})
	rel.Coverage.HeldBaselineGaps = ruleGaps(ix.cfg.Rules, counts.heldBaselineGaps, func(rule string, n int) HeldBaselineGap {
		return HeldBaselineGap{Rule: rule, Series: n}
	})
	rel.Freshness = ix.freshness(release, counts, now)
	rel.Status = releaseStatus(rel)
	return rel, qualifying
}

// confirmedQuiet requires at least one comparable rule and ignores only rules missing a baseline today.
// A held rule can be ruled out by any assessable interval below threshold, but not by missing hold data.
func (ix *rowIndex) confirmedQuiet(series releaseSeries) bool {
	if ix.cfg.excludesBackend(series.Key.BackendName) {
		return false
	}
	assessable := false
	for _, rule := range ix.cfg.Rules {
		current, found := ix.current[series][ix.plan.ReportDate][rule.LookbackDays]
		if !found || current.Relevance < ix.cfg.Filters.MinRelevance {
			return false
		}
		if _, found := ix.baselineRow(series, ix.plan.ReportDate, rule.Baseline); !found {
			continue
		}
		assessable = true
		threshold := rule.threshold(series.Key.Platform)
		below := false
		for offset := 0; offset < rule.HoldReports; offset++ {
			comparison, found := ix.ruleComparison(series, ix.plan.ReportDate.AddDays(-offset), rule)
			if !found || comparison.current.Relevance < ix.cfg.Filters.MinRelevance {
				if offset == 0 {
					return false
				}
				continue
			}
			if comparison.seconds(rule.Percentile) < threshold {
				below = true
				break
			}
		}
		if !below {
			return false
		}
	}
	return assessable
}

// skippedRelease reports a tracked release the plan does not evaluate on the report date.
func skippedRelease(s SkippedRelease) Release {
	return Release{
		Release:    s.Release,
		Status:     StatusSkipped,
		SkipReason: s.Reason,
		Coverage:   Coverage{BaselineGaps: []BaselineGap{}, OverflowGaps: []OverflowGap{}, HeldBaselineGaps: []HeldBaselineGap{}},
	}
}

// seriesOutcome is the result of evaluating every rule for one series.
type seriesOutcome struct {
	// assessable is true when at least one rule could compare the series with its baseline.
	assessable bool
	// qualifying is true when at least one rule matched; series then holds the evidence.
	qualifying bool
	series     Series
}

// evaluateSeries checks every rule for a series and builds the qualifying series record when any
// rule matched.
func (ix *rowIndex) evaluateSeries(rs releaseSeries) seriesOutcome {
	var out seriesOutcome
	if ix.cfg.excludesBackend(rs.Key.BackendName) {
		return out
	}
	var matches []RuleMatch
	var top PercentileRow
	topSeverity := 0.0
	for _, r := range ix.cfg.Rules {
		ro := ix.evaluateRule(rs, r)
		out.assessable = out.assessable || ro.assessable
		if !ro.matched {
			continue
		}
		if sev := severity(ro.match); len(matches) == 0 || sev > topSeverity {
			topSeverity, top = sev, ro.row
		}
		matches = append(matches, ro.match)
	}
	if len(matches) == 0 {
		return out
	}
	// A rule only matches after passing the relevance floor on the report date, so a match is
	// always assessable.
	out.assessable, out.qualifying = true, true
	out.series = Series{
		Release:    rs.Release,
		SeriesKey:  rs.Key,
		ReportDate: ix.plan.ReportDate,
		Relevance:  top.Relevance,
		JobRuns:    top.JobRuns,
		Severity:   topSeverity,
		Matches:    matches,
		Deltas:     ix.seriesDeltas(rs),
		Ranges:     ix.rangeChecks(rs, matches),
	}
	return out
}

// seriesDeltas lists the series' deltas for every baseline and lookback a rule uses. A delta with an
// overflowing percentile is left out because it cannot be encoded as JSON; the matches still carry
// the finite percentile deltas of rules that qualified.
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
		if c, ok := ix.compare(rs, ix.plan.ReportDate, r.Baseline, r.LookbackDays); ok && c.delta.Delta.finite() {
			deltas = append(deltas, c.delta)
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

// seriesCounts tallies a release's series for the freshness checks, which compare the report date
// with earlier ones to detect partial loads and check that baselines join to current series.
type seriesCounts struct {
	onReport, onPrevious int
	// reportByLookback and previousByLookback count series per rule lookback, so a load missing one
	// lookback is caught even when other lookbacks keep the series count unchanged.
	reportByLookback, previousByLookback map[int]int
	// relevant counts series outside the excluded backends that pass the relevance floor, by report
	// date and lookback, over the report date and the freshness history before it.
	relevant map[civil.Date]map[int]int
	// comparable counts series on the report date, outside the excluded backends, that join to each
	// baseline for at least one rule.
	comparable map[BaselineKind]int
	// gaps counts the same series that no rule on a baseline the rules use can compare, by upgrade type.
	gaps map[gapKey]*BaselineGap
	// overflows counts the same series whose percentile delta overflows for a rule, by rule name.
	overflows map[string]int
	// heldBaselineGaps counts the same series missing a baseline row on a report a rule holds over,
	// by rule name.
	heldBaselineGaps map[string]int
}

// gapKey groups baseline gaps.
type gapKey struct {
	baseline    BaselineKind
	upgradeType string
}

func (ix *rowIndex) countSeries(series []releaseSeries) seriesCounts {
	c := seriesCounts{
		reportByLookback:   map[int]int{},
		previousByLookback: map[int]int{},
		relevant:           map[civil.Date]map[int]int{},
		comparable:         map[BaselineKind]int{},
		gaps:               map[gapKey]*BaselineGap{},
		overflows:          map[string]int{},
		heldBaselineGaps:   map[string]int{},
	}
	lookbacks := ix.cfg.currentLookbacks()
	for _, rs := range series {
		onReport, onPrevious := ix.current[rs][ix.plan.ReportDate], ix.current[rs][ix.plan.ReportDate.AddDays(-1)]
		if len(onPrevious) > 0 {
			c.onPrevious++
		}
		for _, lb := range lookbacks {
			if _, ok := onReport[lb]; ok {
				c.reportByLookback[lb]++
			}
			if _, ok := onPrevious[lb]; ok {
				c.previousByLookback[lb]++
			}
		}
		excluded := ix.cfg.excludesBackend(rs.Key.BackendName)
		if !excluded {
			ix.countRelevant(c.relevant, rs)
		}
		if len(onReport) == 0 {
			continue
		}
		c.onReport++
		if excluded {
			continue
		}
		for _, kind := range []BaselineKind{BaselinePrevGA, BaselineDaysAgo} {
			if ix.hasComparison(rs, kind) {
				c.comparable[kind]++
			} else if ix.usesBaseline(kind) {
				ix.countGap(c.gaps, rs, kind)
			}
		}
		for _, r := range ix.cfg.Rules {
			if ix.overflows(rs, r) {
				c.overflows[r.Name]++
			}
			if ix.missesHeldBaseline(rs, r) {
				c.heldBaselineGaps[r.Name]++
			}
		}
	}
	return c
}

// countRelevant adds a series' rows that pass the relevance floor, by report date and lookback.
func (ix *rowIndex) countRelevant(relevant map[civil.Date]map[int]int, rs releaseSeries) {
	for d, byLookback := range ix.current[rs] {
		for lb, row := range byLookback {
			if row.Relevance < ix.cfg.Filters.MinRelevance {
				continue
			}
			if relevant[d] == nil {
				relevant[d] = map[int]int{}
			}
			relevant[d][lb]++
		}
	}
}

// countGap records a series on the report date that no rule on a baseline can compare.
func (ix *rowIndex) countGap(gaps map[gapKey]*BaselineGap, rs releaseSeries, kind BaselineKind) {
	k := gapKey{baseline: kind, upgradeType: rs.Key.UpgradeType}
	if gaps[k] == nil {
		gaps[k] = &BaselineGap{Baseline: kind, UpgradeType: rs.Key.UpgradeType}
	}
	gaps[k].Series++
	for _, r := range ix.cfg.Rules {
		if row, ok := ix.current[rs][ix.plan.ReportDate][r.LookbackDays]; ok && r.Baseline == kind &&
			row.Relevance >= ix.cfg.Filters.MinRelevance {
			gaps[k].RelevantSeries++
			return
		}
	}
}

// baselineGaps lists the counted gaps in a stable order, as an empty list when there are none.
func baselineGaps(c seriesCounts) []BaselineGap {
	gaps := make([]BaselineGap, 0, len(c.gaps))
	for _, g := range c.gaps {
		gaps = append(gaps, *g)
	}
	sort.Slice(gaps, func(i, j int) bool {
		return cmp.Or(cmp.Compare(gaps[i].Baseline, gaps[j].Baseline), cmp.Compare(gaps[i].UpgradeType, gaps[j].UpgradeType)) < 0
	})
	return gaps
}

// ruleGaps lists per-rule series counts in rule order, as an empty list when there are none. gap
// builds the reported entry for a rule name and its count.
func ruleGaps[G any](rules []Rule, counts map[string]int, gap func(rule string, series int) G) []G {
	gaps := []G{}
	for _, r := range rules {
		if n := counts[r.Name]; n > 0 {
			gaps = append(gaps, gap(r.Name, n))
		}
	}
	return gaps
}

// relevantMedian returns the median count of series passing the relevance floor at a lookback over
// the previous report dates in the freshness history. Dates without such series are left out, so a
// missing load does not drag the median down; ok is false when no earlier date has any.
func (ix *rowIndex) relevantMedian(c seriesCounts, lookback int) (float64, bool) {
	var counts []int
	for back := 1; back <= ix.cfg.Freshness.HistoryReports; back++ {
		if n := c.relevant[ix.plan.ReportDate.AddDays(-back)][lookback]; n > 0 {
			counts = append(counts, n)
		}
	}
	if len(counts) == 0 {
		return 0, false
	}
	sort.Ints(counts)
	mid := len(counts) / 2
	if len(counts)%2 == 1 {
		return float64(counts[mid]), true
	}
	return float64(counts[mid-1]+counts[mid]) / 2, true
}

// hasComparison reports whether any rule on a baseline can compute a finite delta for the series on
// the report date.
func (ix *rowIndex) hasComparison(rs releaseSeries, kind BaselineKind) bool {
	for _, r := range ix.cfg.Rules {
		if r.Baseline != kind {
			continue
		}
		if _, ok := ix.ruleComparison(rs, ix.plan.ReportDate, r); ok {
			return true
		}
	}
	return false
}

// freshness decides whether a release's data supports a conclusion on the report date.
func (ix *rowIndex) freshness(release string, c seriesCounts, now time.Time) Freshness {
	f := Freshness{
		SeriesOnReport:   c.onReport,
		SeriesOnPrevious: c.onPrevious,
		PrevGABaseline:   c.comparable[BaselinePrevGA] > 0,
		DaysAgoBaselines: c.comparable[BaselineDaysAgo],
	}
	if latest, ok := ix.plan.ReportDates.Latest[release]; ok {
		f.LatestReportDate = &latest
	}

	var p freshnessProblems
	ix.checkAvailability(&p, c.onReport, f.LatestReportDate)
	ix.checkAge(&p, now)
	if c.onReport > 0 {
		ix.checkSeriesCounts(&p, c)
		ix.checkBaselineJoins(&p, release, c)
	}
	f.Reasons, f.State = p.reasons, p.state()
	return f
}

// freshnessProblems collects why a release's data falls short, so each check adds its own reasons
// and the worst state is chosen once every check has run.
type freshnessProblems struct {
	states  sets.Set[FreshnessState]
	reasons []string
}

// addf records a problem that puts the release in the given state.
func (p *freshnessProblems) addf(state FreshnessState, format string, args ...any) {
	if p.states == nil {
		p.states = sets.New[FreshnessState]()
	}
	p.states.Insert(state)
	p.notef(format, args...)
}

// notef records a reason that explains the data without changing the release's state.
func (p *freshnessProblems) notef(format string, args ...any) {
	p.reasons = append(p.reasons, fmt.Sprintf(format, args...))
}

// state returns the worst recorded state: missing data outranks stale data, which outranks
// incomplete data.
func (p *freshnessProblems) state() FreshnessState {
	for _, s := range []FreshnessState{FreshnessMissing, FreshnessStale, FreshnessIncomplete} {
		if p.states.Has(s) {
			return s
		}
	}
	return FreshnessFresh
}

// checkAvailability records a release with no rows on the report date as stale when its data
// stopped arriving before that date, and as missing otherwise.
func (ix *rowIndex) checkAvailability(p *freshnessProblems, onReport int, latest *civil.Date) {
	rd := ix.plan.ReportDate
	switch {
	case rd.IsZero():
		p.addf(FreshnessMissing, "no report dates found for any tracked release")
	case onReport == 0 && latest != nil && latest.Before(rd) && !ix.plan.Replay:
		p.addf(FreshnessStale, "latest report date %s precedes the scan report date %s", latest, rd)
	case onReport == 0:
		p.addf(FreshnessMissing, "no in-scope rows on report date %s", rd)
	}
}

// checkAge records a current scan whose report date is older than the configured maximum. A replay
// chose its report date, so its age says nothing about the data.
func (ix *rowIndex) checkAge(p *freshnessProblems, now time.Time) {
	if ix.plan.Replay || ix.plan.ReportDate.IsZero() {
		return
	}
	if age := civil.DateOf(now.UTC()).DaysSince(ix.plan.ReportDate); age > ix.cfg.Freshness.MaxReportAgeDays {
		p.addf(FreshnessStale, "report date %s is %d days old", ix.plan.ReportDate, age)
	}
}

// checkSeriesCounts records a partial load: series counts on the report date that fell below
// the configured ratio of earlier report dates, overall or at one lookback.
func (ix *rowIndex) checkSeriesCounts(p *freshnessProblems, c seriesCounts) {
	if ix.droppedBelowRatio(c.onReport, c.onPrevious) {
		p.addf(FreshnessIncomplete, "%d series on the report date versus %d on the previous report date", c.onReport, c.onPrevious)
	}
	for _, lb := range ix.cfg.currentLookbacks() {
		if ix.droppedBelowRatio(c.reportByLookback[lb], c.previousByLookback[lb]) {
			p.addf(FreshnessIncomplete, "%d series with a %d-day lookback on the report date versus %d on the previous report date",
				c.reportByLookback[lb], lb, c.previousByLookback[lb])
		}
		// Rows can all be present while job runs collapse, leaving the rules unable to assess most
		// series; a day-over-day ratio misses that while the count recovers gradually.
		relevant := c.relevant[ix.plan.ReportDate][lb]
		if median, ok := ix.relevantMedian(c, lb); ok && float64(relevant) < ix.cfg.Freshness.MinSeriesRatio*median {
			p.addf(FreshnessIncomplete, "%d series with a %d-day lookback pass the relevance floor on the report date versus a median of %g over the previous %d report dates",
				relevant, lb, median, ix.cfg.Freshness.HistoryReports)
		}
	}
}

// checkBaselineJoins records a baseline the rules use that no series on the report date joins to.
func (ix *rowIndex) checkBaselineJoins(p *freshnessProblems, release string, c seriesCounts) {
	if ix.usesBaseline(BaselinePrevGA) && c.comparable[BaselinePrevGA] == 0 {
		p.addf(FreshnessIncomplete, "no series on the report date joins to a previous GA baseline row")
	}
	if !ix.usesBaseline(BaselineDaysAgo) || c.comparable[BaselineDaysAgo] > 0 {
		return
	}
	daysAgo := ix.cfg.Baselines.DaysAgo.DaysAgo
	agoDate := daysAgoDate(ix.cfg, ix.plan.ReportDate)
	// A release reporting for fewer days than the baseline reaches back has no row to join yet.
	// That is expected, so it is noted without making the release incomplete.
	if first, ok := ix.plan.ReportDates.First[release]; ok && agoDate.Before(first) {
		p.notef("no %d-days-ago baseline yet: the release first reported on %s, after the baseline date %s", daysAgo, first, agoDate)
		return
	}
	p.addf(FreshnessIncomplete, "no series on the report date joins to a %d-days-ago baseline row", daysAgo)
}

// droppedBelowRatio reports whether a count on the report date fell below the configured fraction
// of the count on the previous report date.
func (ix *rowIndex) droppedBelowRatio(onReport, onPrevious int) bool {
	return onPrevious > 0 && float64(onReport) < ix.cfg.Freshness.MinSeriesRatio*float64(onPrevious)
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
// only when every scanned release is fresh, and the worst freshness problem when not. Skipped
// releases do not affect it unless every release was skipped.
func scanStatus(releases []Release) Status {
	if len(releases) == 0 {
		return StatusNoTrackedReleases
	}
	worst := FreshnessFresh
	rank := map[FreshnessState]int{FreshnessFresh: 0, FreshnessIncomplete: 1, FreshnessStale: 2, FreshnessMissing: 3}
	scanned := 0
	for _, r := range releases {
		if r.Status == StatusSkipped {
			continue
		}
		scanned++
		if r.Coverage.Qualifying > 0 {
			return StatusQualifying
		}
		if rank[r.Freshness.State] > rank[worst] {
			worst = r.Freshness.State
		}
	}
	if scanned == 0 {
		return StatusAllReleasesSkipped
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
