package crtest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseJobCoverageTestID(t *testing.T) {
	const job = "periodic-ci-openshift-release-main-nightly-5.1-e2e-vsphere-ovn-serial"
	tests := []struct {
		name           string
		testID         string
		wantCapability string
		wantJob        string
		wantOK         bool
	}{
		{
			name:           "insufficient runs round trip",
			testID:         JobCoverageInsufficientRunsTestID(),
			wantCapability: JobCoverageInsufficientRuns,
			wantOK:         true,
		},
		{
			name:           "unexplained failures round trip",
			testID:         JobCoverageUnexplainedFailuresTestID(job),
			wantCapability: JobCoverageUnexplainedFailures,
			wantJob:        job,
			wantOK:         true,
		},
		{
			name:   "unexplained failures without a job",
			testID: "jobcoverage:unexplainedfailures",
		},
		{
			name:   "insufficient runs with a job",
			testID: "jobcoverage:insufficientruns:" + job,
		},
		{
			name:   "insufficient runs with a trailing delimiter",
			testID: "jobcoverage:insufficientruns:",
		},
		{
			name:   "unexplained failures with a trailing delimiter",
			testID: "jobcoverage:unexplainedfailures:",
		},
		{
			name:   "unknown kind",
			testID: "jobcoverage:something",
		},
		{
			name:   "not a job coverage ID",
			testID: "spotcheck-30d:etcd:scaling",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capability, jobName, ok := ParseJobCoverageTestID(tt.testID)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantCapability, capability)
			assert.Equal(t, tt.wantJob, jobName)
		})
	}
}

func TestIsJobCoverageTestID(t *testing.T) {
	assert.True(t, IsJobCoverageTestID(JobCoverageInsufficientRunsTestID()))
	assert.True(t, IsJobCoverageTestID(JobCoverageUnexplainedFailuresTestID("some-job")))
	assert.False(t, IsJobCoverageTestID("spotcheck-30d:etcd:scaling"))
	assert.False(t, IsJobCoverageTestID(""))
}

func TestJobCoverageIDsDoNotCollideWithSpotCheck(t *testing.T) {
	assert.False(t, IsSpotCheckTestID(JobCoverageInsufficientRunsTestID()))
	assert.False(t, IsSpotCheckTestID(JobCoverageUnexplainedFailuresTestID("some-job")))
}
