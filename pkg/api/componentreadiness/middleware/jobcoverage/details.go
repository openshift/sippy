package jobcoverage

import (
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/sippy/pkg/api/componentreadiness/utils"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crstatus"
	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
)

// TestDetails returns the runs behind a job coverage finding, keyed by normalized job name, for the test
// details drill-down. Insufficient runs findings cover every job in the requested variant combination;
// unexplained failures findings cover the one job named in the test ID.
func TestDetails(runs []crstatus.JobCoverageRun, testID string, requestedVariants map[string]string,
	dbGroupBy sets.Set[string]) map[string][]crstatus.TestDetailsSummary {
	capability, jobName, ok := crtest.ParseJobCoverageTestID(testID)
	if !ok {
		return nil
	}
	details := map[string][]crstatus.TestDetailsSummary{}
	for _, run := range runs {
		if capability == crtest.JobCoverageUnexplainedFailures && run.ProwJobName != jobName {
			continue
		}
		if !matchesRequestedVariants(run.JobVariants, requestedVariants) {
			continue
		}
		key := crtest.KeyWithVariants{TestID: testID, Variants: groupVariants(run.JobVariants, dbGroupBy)}
		successCount := 0
		if run.Passed {
			successCount = 1
		}
		normalizedName := utils.NormalizeProwJobName(run.ProwJobName)
		details[normalizedName] = append(details[normalizedName], crstatus.TestDetailsSummary{
			TestKey:    key,
			TestKeyStr: key.Encode(),
			ProwJob:    normalizedName,
			TestName:   crtest.JobCoverageTestName(capability, jobName),
			Stats:      crtest.NewTestStats(successCount, 1-successCount, 0, false),
			JobRuns: []crstatus.JobRunDetail{{
				ProwJobRunID: run.ProwJobRunID,
				ProwJobURL:   run.ProwJobURL,
				StartTime:    run.StartTime,
				Count:        crtest.Count{TotalCount: 1, SuccessCount: successCount},
				TestFailures: run.TestFailures,
			}},
		})
	}
	return details
}

func matchesRequestedVariants(jobVariants, requested map[string]string) bool {
	for name, value := range requested {
		if jobVariants[name] != value {
			return false
		}
	}
	return true
}
