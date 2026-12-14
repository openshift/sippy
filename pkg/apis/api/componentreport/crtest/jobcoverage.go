package crtest

import (
	"fmt"
	"strings"
)

// Job coverage findings have no real test, so what was found (and for which job) is encoded into a
// synthetic test ID. They flag jobs that look covered by a view but cannot produce a regression.
const (
	// JobCoverageTestIDPrefix starts every synthetic job coverage test ID.
	JobCoverageTestIDPrefix = "jobcoverage:"

	// JobCoverageComponent owns job coverage findings whose jobs have no single owning component in the
	// variant registry, so they go to the team that can route them.
	JobCoverageComponent = "Test Framework"

	// JobCoverageInsufficientRuns flags a variant combination that ran fewer times than the view's
	// minimum failure count without passing, so no test in it can ever regress.
	JobCoverageInsufficientRuns = "InsufficientRuns"

	// JobCoverageUnexplainedFailures flags a job that keeps failing without failing any test that
	// Component Readiness tracks, so its failures are invisible.
	JobCoverageUnexplainedFailures = "UnexplainedFailures"
)

// IsJobCoverageTestID returns true if the test ID was generated for a job coverage finding.
func IsJobCoverageTestID(testID string) bool {
	return strings.HasPrefix(testID, JobCoverageTestIDPrefix)
}

// JobCoverageInsufficientRunsTestID returns the synthetic test ID for an insufficient runs finding. The
// variant combination it applies to is carried by the test key's variants, not the ID.
func JobCoverageInsufficientRunsTestID() string {
	return JobCoverageTestIDPrefix + strings.ToLower(JobCoverageInsufficientRuns)
}

// JobCoverageUnexplainedFailuresTestID returns the synthetic test ID for an unexplained failures finding
// on a single job.
func JobCoverageUnexplainedFailuresTestID(jobName string) string {
	return JobCoverageTestIDPrefix + strings.ToLower(JobCoverageUnexplainedFailures) + ":" + jobName
}

// ParseJobCoverageTestID reverses the job coverage test ID helpers, returning the capability and, for
// unexplained failures, the job name. ok is false for IDs that are not valid job coverage IDs.
func ParseJobCoverageTestID(testID string) (capability, jobName string, ok bool) {
	rest, found := strings.CutPrefix(testID, JobCoverageTestIDPrefix)
	if !found {
		return "", "", false
	}
	kind, jobName, hasJob := strings.Cut(rest, ":")
	switch kind {
	case strings.ToLower(JobCoverageInsufficientRuns):
		// Any job segment, even an empty one, would not match the canonical ID findings are stored under.
		if hasJob {
			return "", "", false
		}
		return JobCoverageInsufficientRuns, "", true
	case strings.ToLower(JobCoverageUnexplainedFailures):
		if jobName == "" {
			return "", "", false
		}
		return JobCoverageUnexplainedFailures, jobName, true
	}
	return "", "", false
}

// JobCoverageTestName returns the display name for a job coverage finding.
func JobCoverageTestName(capability, jobName string) string {
	if capability == JobCoverageInsufficientRuns {
		return "[job-coverage] variant combination must run often enough to detect regressions"
	}
	return fmt.Sprintf("[job-coverage] %s must pass or fail with tracked tests", jobName)
}
