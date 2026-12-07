package disruptionscan

import (
	"fmt"
	"slices"

	"cloud.google.com/go/civil"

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

// trackedReleases returns the releases with the disruptionTracking capability, narrowed to one
// release when the request names it.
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
	return tracked, nil
}

// selectPrevGA reproduces the prev-GA view's baseline choice: the release with the metrics
// capability and the latest GA date. Only releases GA'd by the report date count, so a replay
// compares against the baseline that was current on that date.
func selectPrevGA(releases []v1.Release, reportDate civil.Date) *PrevGABaseline {
	var best *PrevGABaseline
	for _, r := range releases {
		if !r.Capabilities[v1.MetricsCap] || r.GADate == nil || r.GADate.After(reportDate) {
			continue
		}
		if best == nil || r.GADate.After(best.GADate) {
			best = &PrevGABaseline{Release: r.Release, GADate: *r.GADate}
		}
	}
	return best
}

// newPlan fixes the report date and baselines. Without as_of the report date is the latest one any
// tracked release has; latest holds each release's latest report date on or before as_of.
func newPlan(cfg Config, req Request, releases []v1.Release, tracked []string, latest map[string]civil.Date) Plan {
	plan := Plan{
		Releases:          tracked,
		CurrentLookbacks:  cfg.currentLookbacks(),
		LatestReportDates: latest,
	}
	if req.AsOf != nil {
		plan.ReportDate = *req.AsOf
		plan.Replay = true
	} else {
		for _, d := range latest {
			if d.After(plan.ReportDate) {
				plan.ReportDate = d
			}
		}
	}
	if !plan.ReportDate.IsZero() {
		plan.PrevGA = selectPrevGA(releases, plan.ReportDate)
		plan.HeldPrevGAs = heldPrevGAs(cfg, plan, releases)
	}
	return plan
}

// heldPrevGAs selects the baselines in effect on the current report dates before the report
// date's baseline went GA, so each held report is compared as it was on its own date.
func heldPrevGAs(cfg Config, plan Plan, releases []v1.Release) []PrevGABaseline {
	if plan.PrevGA == nil {
		return nil
	}
	var held []PrevGABaseline
	for d := plan.earliestCurrentDate(cfg); d.Before(plan.PrevGA.GADate); d = d.AddDays(1) {
		if b := selectPrevGA(releases, d); b != nil && !slices.Contains(held, *b) {
			held = append(held, *b)
		}
	}
	return held
}
