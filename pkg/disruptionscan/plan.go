package disruptionscan

import (
	"fmt"
	"slices"
	"strings"

	"cloud.google.com/go/civil"
	"github.com/hashicorp/go-version"

	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
)

// RequestError marks a request the caller must correct, as opposed to a data source failure.
type RequestError struct {
	msg string
}

func (e *RequestError) Error() string { return e.msg }

func requestErrorf(format string, args ...any) error {
	return &RequestError{msg: fmt.Sprintf(format, args...)}
}

// trackedReleases returns the releases with the disruptionTracking capability, newest first,
// narrowed to one release when the request names it. The order is canonical so the release load
// order changes neither the plan nor the scan cache key.
func trackedReleases(releases []v1.Release, only string) ([]string, error) {
	var tracked []string
	for _, r := range releases {
		if r.Capabilities[v1.DisruptionTrackingCap] && (only == "" || r.Release == only) {
			tracked = append(tracked, r.Release)
		}
	}
	if only != "" && len(tracked) == 0 {
		return nil, requestErrorf("release %q does not have the %s capability", only, v1.DisruptionTrackingCap)
	}
	slices.SortFunc(tracked, func(a, b string) int { return compareReleases(b, a) })
	return tracked, nil
}

// compareReleases orders release names by version, so choices between releases do not depend on
// the order BigQuery returns them in. A name that does not parse as a version sorts before one
// that does, and names that compare equal as versions fall back to a string comparison, so the
// order is total.
func compareReleases(a, b string) int {
	va, errA := version.NewVersion(a)
	vb, errB := version.NewVersion(b)
	switch {
	case errA == nil && errB == nil:
		if c := va.Compare(vb); c != 0 {
			return c
		}
	case errA == nil:
		return 1
	case errB == nil:
		return -1
	}
	return strings.Compare(a, b)
}

// selectPrevGA reproduces the prev-GA view's baseline choice: the release with the metrics
// capability and the latest GA date. Only releases GA'd by the report date count, so a replay
// compares against the baseline that was current on that date. Releases sharing the latest GA
// date resolve to the highest version, so the choice does not depend on load order.
func selectPrevGA(releases []v1.Release, reportDate civil.Date) *PrevGABaseline {
	var best *PrevGABaseline
	for _, r := range releases {
		if !r.Capabilities[v1.MetricsCap] || r.GADate == nil || r.GADate.After(reportDate) {
			continue
		}
		if best == nil || r.GADate.After(best.GADate) ||
			(*r.GADate == best.GADate && compareReleases(r.Release, best.Release) > 0) {
			best = &PrevGABaseline{Release: r.Release, GADate: *r.GADate}
		}
	}
	return best
}

// newPlan fixes the report date, the releases to evaluate, and the baselines. Without as_of the
// report date is the latest one any tracked release has.
func newPlan(cfg Config, req Request, releases []v1.Release, tracked []string, dates ReportDates) Plan {
	plan := Plan{
		Releases:          tracked,
		CurrentLookbacks:  cfg.currentLookbacks(),
		LatestReportDates: dates.Latest,
		FirstReportDates:  dates.First,
		PreviousReleases:  previousReleases(releases),
	}
	if req.AsOf != nil {
		plan.ReportDate = *req.AsOf
		plan.Replay = true
	} else {
		for _, d := range dates.Latest {
			if d.After(plan.ReportDate) {
				plan.ReportDate = d
			}
		}
	}
	if !plan.ReportDate.IsZero() {
		plan.Releases, plan.Skipped = inDevelopment(releases, tracked, dates.First, plan.ReportDate)
		plan.PrevGA = selectPrevGA(releases, plan.ReportDate)
		plan.HeldPrevGAs = heldPrevGAs(cfg, plan, releases)
	}
	return plan
}

// previousReleases maps each release to its immediate predecessor, leaving out releases without one.
func previousReleases(releases []v1.Release) map[string]string {
	previous := map[string]string{}
	for _, r := range releases {
		if r.PreviousRelease != "" {
			previous[r.Release] = r.PreviousRelease
		}
	}
	return previous
}

// inDevelopment splits tracked releases into those to scan on the report date and those to skip.
// A release that has gone GA would be its own prev-GA baseline, comparing every series with its own
// GA-date row, so the alerts only cover releases in development; a release that has not started
// reporting would otherwise read as missing data.
func inDevelopment(releases []v1.Release, tracked []string, first map[string]civil.Date, reportDate civil.Date) ([]string, []SkippedRelease) {
	byName := make(map[string]v1.Release, len(releases))
	for _, r := range releases {
		byName[r.Release] = r
	}
	var active []string
	var skipped []SkippedRelease
	for _, name := range tracked {
		if reason := skipReason(byName[name], first, reportDate); reason != "" {
			skipped = append(skipped, SkippedRelease{Release: name, Reason: reason})
		} else {
			active = append(active, name)
		}
	}
	return active, skipped
}

// skipReason returns why a release is not scanned on the report date, or "" when it is.
func skipReason(r v1.Release, first map[string]civil.Date, reportDate civil.Date) string {
	switch f, ok := first[r.Release]; {
	case r.GADate != nil && !reportDate.Before(*r.GADate):
		return fmt.Sprintf("release went GA on %s, on or before the report date; prev-GA deltas would compare it with its own GA-date rows", r.GADate)
	case r.DevelopmentStartDate != nil && r.DevelopmentStartDate.After(reportDate):
		return fmt.Sprintf("release development starts on %s, after the report date", r.DevelopmentStartDate)
	case ok && f.After(reportDate):
		return fmt.Sprintf("release first reported on %s, after the report date", f)
	}
	return ""
}

// heldPrevGAs selects the baselines in effect on the current report dates before the report
// date's baseline went GA, so each held report is compared as it was on its own date.
func heldPrevGAs(cfg Config, plan Plan, releases []v1.Release) []PrevGABaseline {
	if plan.PrevGA == nil {
		return nil
	}
	var held []PrevGABaseline
	for d := plan.holdStart(cfg); d.Before(plan.PrevGA.GADate); d = d.AddDays(1) {
		if b := selectPrevGA(releases, d); b != nil && !slices.Contains(held, *b) {
			held = append(held, *b)
		}
	}
	return held
}
