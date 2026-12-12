package jobcoverage

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/reqopts"
)

// componentVariant is the job variant the variant registry sets to name a job's owning component.
const componentVariant = "Component"

// remedy lists the usual ways to resolve a finding, appended to every explanation. Component mapping is
// kept separate because it only changes who sees the finding, and only suits jobs testing one component.
const remedy = "Fix the job, run it more often, or move it to a spot-check tier. " +
	"If the job exercises a single component, map it to that component so its findings route to the owning team."

// Finding is a job or variant combination that looks covered by a view but cannot produce a regression.
type Finding struct {
	// Status is the synthetic test status merged into the report's sample status.
	Status       crstatus.TestStatus
	ReportStatus crtest.Status
	Explanation  string
}

// runTally accumulates the runs of one job or one variant combination.
type runTally struct {
	total       int
	passes      int
	explained   int
	unexplained int
	jobs        sets.Set[string]
	// owningComponents holds each run's owning component from the job's Component variant, "" when unmapped.
	owningComponents sets.Set[string]
	variants         map[string]string
	lastFailure      time.Time
}

// component routes the finding to the owning component every run agrees on, so findings follow the variant registry's
// job to component mappings as they grow. Unowned or mixed ownership falls back to the catch-all component.
func (t *runTally) component() string {
	if t.owningComponents.Len() == 1 {
		if component := sets.List(t.owningComponents)[0]; component != "" {
			return component
		}
	}
	return crtest.JobCoverageComponent
}

func (t *runTally) add(run crstatus.JobCoverageRun) {
	t.total++
	t.jobs.Insert(run.ProwJobName)
	t.owningComponents.Insert(run.JobVariants[componentVariant])
	switch {
	case run.Passed:
		t.passes++
		return
	case run.HasTrackedFailure:
		t.explained++
	default:
		t.unexplained++
	}
	if run.StartTime.After(t.lastFailure) {
		t.lastFailure = run.StartTime
	}
}

// Evaluate finds variant combinations with too few runs to regress and jobs failing without tracked test
// failures, returning findings keyed by encoded test key. minimumFailure is the view's threshold for
// reporting a regression. Only flagged rows are returned, so a healthy view gains no rows.
func Evaluate(runs []crstatus.JobCoverageRun, minimumFailure int, dbGroupBy sets.Set[string]) map[string]Finding {
	minimumFailure = max(minimumFailure, 1)
	cells := map[string]*runTally{}
	jobs := map[string]*runTally{}
	tallyFor := func(tallies map[string]*runTally, key string, variants map[string]string) *runTally {
		t, ok := tallies[key]
		if !ok {
			t = &runTally{jobs: sets.New[string](), owningComponents: sets.New[string](), variants: variants}
			tallies[key] = t
		}
		return t
	}
	for _, run := range runs {
		variants := groupVariants(run.JobVariants, dbGroupBy)
		tallyFor(cells, crtest.EncodeVariants(variants), variants).add(run)
		tallyFor(jobs, run.ProwJobName, variants).add(run)
	}

	findings := map[string]Finding{}
	for _, cell := range cells {
		// Component Readiness aggregates a cell's runs, so enough runs from any of its jobs cover it.
		if cell.passes > 0 || cell.total >= minimumFailure {
			continue
		}
		addFinding(findings, crtest.JobCoverageInsufficientRunsTestID(), crtest.JobCoverageInsufficientRuns, "",
			cell, crtest.SignificantRegression, fmt.Sprintf(
				"This variant combination had %d run(s) and no passes in the sample window, below the %d needed "+
					"for any test in it to regress. Jobs: %s. %s",
				cell.total, minimumFailure, strings.Join(sets.List(cell.jobs), ", "), remedy))
	}
	for name, job := range jobs {
		// A job that produces no tracked results adds nothing to its cell, so it is judged on its own.
		if job.passes > 0 || job.unexplained < minimumFailure || job.unexplained <= job.explained {
			continue
		}
		addFinding(findings, crtest.JobCoverageUnexplainedFailuresTestID(name), crtest.JobCoverageUnexplainedFailures,
			name, job, crtest.ExtremeRegression, fmt.Sprintf(
				"%d of %d run(s) failed without failing any test Component Readiness tracks, and none passed, "+
					"so its failures cannot show up as test regressions. %s",
				job.unexplained, job.total, remedy))
	}
	return findings
}

func addFinding(findings map[string]Finding, testID, capability, jobName string, tally *runTally,
	reportStatus crtest.Status, explanation string) {
	key := crtest.KeyWithVariants{TestID: testID, Variants: tally.variants}
	findings[key.Encode()] = Finding{
		Status: crstatus.TestStatus{
			TestID:       testID,
			TestName:     crtest.JobCoverageTestName(capability, jobName),
			Component:    tally.component(),
			Capabilities: []string{capability},
			Variants:     tally.variants,
			Count:        crtest.Count{TotalCount: tally.total, SuccessCount: tally.passes},
			LastFailure:  tally.lastFailure,
		},
		ReportStatus: reportStatus,
		Explanation:  explanation,
	}
}

// groupVariants keeps only the variants the report groups rows by.
func groupVariants(variants map[string]string, dbGroupBy sets.Set[string]) map[string]string {
	grouped := make(map[string]string, dbGroupBy.Len())
	for name, value := range variants {
		if dbGroupBy.Has(name) {
			grouped[name] = value
		}
	}
	return grouped
}

// matchesTestFilters applies the request's capability and exact test filters. The regular status queries
// filter on these in SQL, and findings are merged in afterwards, so they would otherwise bypass them. The
// component filter is left to report generation, as for regular tests.
func matchesTestFilters(reqOptions reqopts.RequestOptions, status crstatus.TestStatus) bool {
	capability := status.Capabilities[0]
	if len(reqOptions.Capabilities) > 0 &&
		!slices.ContainsFunc(reqOptions.Capabilities, func(c string) bool { return strings.EqualFold(c, capability) }) {
		return false
	}
	if len(reqOptions.TestIDOptions) == 1 {
		tid := reqOptions.TestIDOptions[0]
		if tid.TestID != "" && tid.TestID != status.TestID {
			return false
		}
		if tid.Capability != "" && !strings.EqualFold(tid.Capability, capability) {
			return false
		}
	}
	return true
}
